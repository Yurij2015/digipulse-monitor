package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"monitor/internal/config"
	"monitor/internal/service"

	"github.com/redis/go-redis/v9"
)

const slowThresholdMS = 3000

type CheckTask struct {
	ID              string      `json:"id"`
	ConfigurationID uint        `json:"configuration_id"`
	SiteID          uint        `json:"site_id"`
	URL             string      `json:"url"`
	Type            string      `json:"type"`
	Params          interface{} `json:"params"`
	UpdateInterval  int         `json:"update_interval"`
	ScheduledAt     string      `json:"scheduled_at"`
}

func (t *CheckTask) GetParamsMap() map[string]interface{} {
	if m, ok := t.Params.(map[string]interface{}); ok {
		return m
	}
	return make(map[string]interface{})
}

type CheckResult struct {
	ConfigurationID uint                   `json:"configuration_id"`
	Status          string                 `json:"status"`
	ResponseTimeMS  *int64                 `json:"response_time_ms,omitempty"`
	ErrorMessage    string                 `json:"error_message,omitempty"`
	Metadata        map[string]interface{} `json:"metadata,omitempty"`
	ScheduledAt     *time.Time             `json:"scheduled_at,omitempty"`
	ExecutedAt      time.Time              `json:"executed_at"`
}

type workerMetrics struct {
	processed atomic.Int64
	up        atomic.Int64
	slow      atomic.Int64
	down      atomic.Int64
	skipped   atomic.Int64
	errors    atomic.Int64
}

type Worker struct {
	cfg            *config.Config
	redis          *redis.Client
	geo            *service.GeoIPService
	ssl            *service.SSLService
	pingRunner     PingRunner
	dnsOnce        sync.Once
	directDNS      *directDNSResolver
	httpClientOnce sync.Once
	sharedHTTP     *http.Client
	lastExecuted   map[uint]time.Time
	lastExecMu     sync.Mutex
	internetOnline atomic.Bool
	metrics        workerMetrics
}

func NewWorker(cfg *config.Config) *Worker {
	rdb := redis.NewClient(&redis.Options{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	})

	w := &Worker{
		cfg:          cfg,
		redis:        rdb,
		geo:          service.NewGeoIPService(),
		ssl:          service.NewSSLService(),
		pingRunner:   ExecPingRunner{},
		lastExecuted: make(map[uint]time.Time),
	}
	w.internetOnline.Store(true) // assume online until first probe
	return w
}

func (w *Worker) dns() *directDNSResolver {
	w.dnsOnce.Do(func() {
		w.directDNS = newDirectDNSResolver()
	})
	return w.directDNS
}

func (w *Worker) httpClient() *http.Client {
	w.httpClientOnce.Do(func() {
		w.sharedHTTP = &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				DialContext:         w.dns().dialContext,
				MaxIdleConns:        200,
				MaxIdleConnsPerHost: 10,
				IdleConnTimeout:     30 * time.Second,
				TLSHandshakeTimeout: 5 * time.Second,
			},
		}
	})
	return w.sharedHTTP
}

func (w *Worker) maxConcurrency() int {
	if w.cfg != nil && w.cfg.Worker.MaxConcurrency > 0 {
		return w.cfg.Worker.MaxConcurrency
	}
	return 100
}

func (w *Worker) logPeriodicSummary(ctx context.Context) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			processed := w.metrics.processed.Swap(0)
			up := w.metrics.up.Swap(0)
			slow := w.metrics.slow.Swap(0)
			down := w.metrics.down.Swap(0)
			skipped := w.metrics.skipped.Swap(0)
			errs := w.metrics.errors.Swap(0)

			if processed == 0 && skipped == 0 && errs == 0 {
				continue
			}

			log.Printf("Monitor summary (60s): processed=%d up=%d slow=%d down=%d skipped=%d errors=%d",
				processed, up, slow, down, skipped, errs)
		}
	}
}

func (w *Worker) Start(ctx context.Context) {
	concurrency := w.maxConcurrency()
	log.Printf("Starting Redis worker (Queue mode, max_concurrency=%d) on key: %s", concurrency, w.cfg.Redis.ChannelName)
	log.Printf("Heartbeat Redis key: %s", w.cfg.Redis.HeartbeatKey)
	if w.cfg.Connectivity.InternetCheckEnabled {
		log.Printf("Outbound internet check enabled (probe: %s, interval: %v)",
			w.cfg.Connectivity.InternetProbeURL, w.cfg.Connectivity.ProbeInterval)
		go w.runInternetProber(ctx)
	}

	go w.logPeriodicSummary(ctx)

	// Start a dedicated heartbeat goroutine so it never blocks on BRPop
	go func() {
		w.sendHeartbeat(ctx) // Initial heartbeat
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.sendHeartbeat(ctx)
			}
		}
	}()

	// Fixed-size worker pool bounds goroutines and OS threads under burst load.
	tasksCh := make(chan CheckTask, concurrency*2)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range tasksCh {
				w.processTask(task)
			}
		}()
	}
	defer func() {
		close(tasksCh)
		wg.Wait()
	}()

	for {
		select {
		case <-ctx.Done():
			log.Println("Worker shutting down...")
			return
		default:
			if w.cfg.Connectivity.InternetCheckEnabled && !w.internetOnline.Load() {
				if !w.sleepOrDone(ctx, w.cfg.Connectivity.OfflineWait) {
					return
				}
				continue
			}

			brPopBlock := w.cfg.Connectivity.RedisBRPopBlock
			if !w.cfg.Connectivity.InternetCheckEnabled {
				brPopBlock = 0
			}

			res, err := w.redis.BRPop(ctx, brPopBlock, w.cfg.Redis.ChannelName).Result()
			if errors.Is(err, redis.Nil) {
				continue
			}

			if err != nil {
				if err != ctx.Err() {
					log.Printf("Error popping task: %v", err)
				}
				continue
			}

			if len(res) < 2 {
				continue
			}

			var task CheckTask
			if err := json.Unmarshal([]byte(res[1]), &task); err != nil {
				w.metrics.errors.Add(1)
				log.Printf("Error unmarshaling task: %v", err)
				continue
			}

			select {
			case tasksCh <- task:
			case <-ctx.Done():
				log.Println("Worker shutting down...")
				return
			}
		}
	}
}

func (w *Worker) outboundInternetReachable(ctx context.Context) bool {
	if !w.cfg.Connectivity.InternetCheckEnabled {
		return true
	}

	probeCtx, cancel := context.WithTimeout(ctx, w.cfg.Connectivity.ProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, w.cfg.Connectivity.InternetProbeURL, nil)
	if err != nil {
		return false
	}

	req.Header.Set("User-Agent", "DigiPulse-Monitor/Connectivity-Probe")

	client := &http.Client{Timeout: w.cfg.Connectivity.ProbeTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}

	defer func(Body io.ReadCloser) {
		_, _ = io.Copy(io.Discard, Body)
		err := Body.Close()
		if err != nil {
			log.Printf("Error closing connectivity probe body: %v", err)
		}
	}(resp.Body)

	return resp.StatusCode < http.StatusInternalServerError
}

func (w *Worker) runInternetProber(ctx context.Context) {
	probe := func() {
		online := w.outboundInternetReachable(ctx)
		prev := w.internetOnline.Swap(online)
		if prev && !online {
			log.Printf("Internet connectivity lost (probe: %s)", w.cfg.Connectivity.InternetProbeURL)
		} else if !prev && online {
			log.Printf("Internet connectivity restored (probe: %s)", w.cfg.Connectivity.InternetProbeURL)
		}
	}

	probe() // initial check at startup

	ticker := time.NewTicker(w.cfg.Connectivity.ProbeInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			probe()
		}
	}
}

func (w *Worker) sleepOrDone(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (w *Worker) processTask(task CheckTask) {
	executedAt := time.Now()

	if task.UpdateInterval > 0 {
		minInterval := time.Duration(task.UpdateInterval) * time.Second
		w.lastExecMu.Lock()
		last, seen := w.lastExecuted[task.ConfigurationID]
		if seen && executedAt.Sub(last) < minInterval {
			w.lastExecMu.Unlock()
			w.metrics.skipped.Add(1)
			return
		}
		w.lastExecuted[task.ConfigurationID] = executedAt
		w.lastExecMu.Unlock()
	}

	var scheduledAt *time.Time
	if task.ScheduledAt != "" {
		if t, err := time.Parse(time.RFC3339, task.ScheduledAt); err == nil {
			scheduledAt = &t
		}
	}

	w.reportResult(w.runCheckWithRetry(task, scheduledAt))
}

// runCheckWithRetry re-runs a check that returned "down" up to Retry.MaxRetries
// times, so a single transient failure (lost ICMP packets, TCP reset, DNS blip)
// is not reported as an outage. Only the final attempt's result is returned.
func (w *Worker) runCheckWithRetry(task CheckTask, scheduledAt *time.Time) CheckResult {
	maxAttempts := 1
	var retryDelay time.Duration
	if w.cfg != nil {
		maxAttempts += max(w.cfg.Retry.MaxRetries, 0)
		retryDelay = w.cfg.Retry.RetryDelay
	}

	var result CheckResult
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		result = w.runCheck(task, scheduledAt)

		if result.Status != "down" {
			return result
		}

		if attempt < maxAttempts {
			time.Sleep(retryDelay)
		}
	}

	return result
}

func (w *Worker) runCheck(task CheckTask, scheduledAt *time.Time) CheckResult {
	result := CheckResult{
		ConfigurationID: task.ConfigurationID,
		ExecutedAt:      time.Now(),
		ScheduledAt:     scheduledAt,
	}

	switch task.Type {
	case "http":
		w.checkHTTP(&task, &result)
	case "ssl":
		w.checkSSL(&task, &result)
	case "dns":
		w.checkDNS(&task, &result)
	case "port":
		w.checkPort(&task, &result)
	case "ping":
		w.checkPing(&task, &result)
	default:
		w.checkHTTP(&task, &result)
	}

	// Clamp sub-millisecond up results to 1ms so they don't look like an error.
	// SSL cache hits omit response_time_ms entirely.
	if result.Status == "up" && result.ResponseTimeMS != nil && *result.ResponseTimeMS <= 0 {
		one := int64(1)
		result.ResponseTimeMS = &one
	}

	return result
}

func (w *Worker) checkHTTP(task *CheckTask, result *CheckResult) {
	start := time.Now()
	client := w.httpClient()

	var remoteIP string
	trace := &httptrace.ClientTrace{
		GotConn: func(connInfo httptrace.GotConnInfo) {
			remoteIP, _, _ = net.SplitHostPort(connInfo.Conn.RemoteAddr().String())
		},
	}

	req, err := http.NewRequest("GET", task.URL, nil)
	if err != nil {
		result.Status = "down"
		result.ErrorMessage = "Request creation failed: " + err.Error()
		return
	}

	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))

	// Set common headers to avoid being blocked as a bot
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; DigiPulse/1.0)")
	req.Header.Set("Accept", "*/*")

	resp, err := client.Do(req)
	ms := time.Since(start).Milliseconds()
	result.ResponseTimeMS = &ms

	w.enrichWithGeo(result, remoteIP)

	if err != nil {
		result.Status = "down"
		result.ErrorMessage = err.Error()
		return
	}
	defer func(Body io.ReadCloser) {
		_, _ = io.Copy(io.Discard, io.LimitReader(Body, 4096))
		err := Body.Close()
		if err != nil {
			log.Printf("Error closing response body: %v", err)
		}
	}(resp.Body)

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 400:
		if *result.ResponseTimeMS >= slowThresholdMS {
			result.Status = "slow"
		} else {
			result.Status = "up"
		}
	case resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 429:
		// Server responded and actively denied the request — site is up, bot is blocked.
		result.Status = "up"
	default:
		result.Status = "down"
		result.ErrorMessage = fmt.Sprintf("HTTP Status: %d", resp.StatusCode)
	}
}

func (w *Worker) checkSSL(task *CheckTask, result *CheckResult) {
	info, probeMs, err := w.ssl.GetInfo(task.URL)
	result.ResponseTimeMS = probeMs

	if err != nil {
		result.Status = "down"
		result.ErrorMessage = "SSL Check Error: " + err.Error()
		return
	}

	result.Status = "up"
	md := map[string]interface{}{
		"issuer":         info.Issuer,
		"days_remaining": info.DaysRemaining,
		"expires_at":     info.ExpiresAt.Format(time.RFC3339),
	}
	if probeMs == nil {
		md["ssl_cert_from_cache"] = true
	}
	result.Metadata = md

	if ips, err := w.dns().lookupIPv4Cached(context.Background(), extractHost(task.URL)); err == nil && len(ips) > 0 {
		w.enrichWithGeo(result, ips[0].String())
	}
}

func (w *Worker) checkDNS(task *CheckTask, result *CheckResult) {
	start := time.Now()
	ips, err := w.dns().lookupIPv4(context.Background(), extractHost(task.URL))
	ms := time.Since(start).Milliseconds()
	result.ResponseTimeMS = &ms

	if err != nil || len(ips) == 0 {
		result.Status = "down"
		result.ErrorMessage = "DNS Lookup failed"
		if err != nil {
			result.ErrorMessage += ": " + err.Error()
		}
		return
	}

	ipStrs := make([]string, len(ips))
	for i, ip := range ips {
		ipStrs[i] = ip.String()
	}

	result.Status = "up"
	result.Metadata = map[string]interface{}{
		"ips": ipStrs,
	}

	w.enrichWithGeo(result, ips[0].String())
}

func (w *Worker) checkPort(task *CheckTask, result *CheckResult) {
	params := task.GetParamsMap()
	portStr, ok := params["port"].(string)
	if !ok {
		// Try float64 if it came from JSON as number
		if portNum, ok := params["port"].(float64); ok {
			portStr = strconv.Itoa(int(portNum))
		} else {
			portStr = "443" // Default
		}
	}

	host := extractHost(task.URL)

	start := time.Now()
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := w.dns().dialContext(dialCtx, "tcp4", net.JoinHostPort(host, portStr))
	ms := time.Since(start).Milliseconds()
	result.ResponseTimeMS = &ms

	if err != nil {
		result.Status = "down"
		result.ErrorMessage = "Port not reachable: " + err.Error()
		return
	}
	defer func(conn net.Conn) {
		err := conn.Close()
		if err != nil {
			log.Printf("Error closing port connection: %v", err)
		}
	}(conn)

	result.Status = "up"

	if remoteIP, _, err := net.SplitHostPort(conn.RemoteAddr().String()); err == nil {
		w.enrichWithGeo(result, remoteIP)
	}
}

func (w *Worker) checkPing(task *CheckTask, result *CheckResult) {
	host := extractHost(task.URL)

	if ips, err := w.dns().lookupIPv4Cached(context.Background(), host); err == nil && len(ips) > 0 {
		w.enrichWithGeo(result, ips[0].String())
	}

	runner := w.pingRunner
	if runner == nil {
		runner = ExecPingRunner{}
	}

	output, err := runner.Run(context.Background(), host)
	applyPingOutput(result, output, err)
}

func (w *Worker) enrichWithGeo(result *CheckResult, ip string) {
	if ip == "" {
		return
	}
	if result.Metadata == nil {
		result.Metadata = make(map[string]interface{})
	}
	result.Metadata["ip"] = ip
	if w.geo == nil {
		return
	}
	if geo, err := w.geo.GetInfo(ip); err == nil {
		result.Metadata["country"] = geo.Country
		result.Metadata["country_code"] = geo.CountryCode
		result.Metadata["city"] = geo.City
		result.Metadata["isp"] = geo.ISP
		result.Metadata["org"] = geo.Org
	}
}

func extractHost(rawURL string) string {
	if idx := strings.Index(rawURL, "://"); idx != -1 {
		rawURL = rawURL[idx+3:]
	}
	if idx := strings.Index(rawURL, "/"); idx != -1 {
		rawURL = rawURL[:idx]
	}
	return rawURL
}

func (w *Worker) reportResult(result CheckResult) {
	payload, err := json.Marshal(result)
	if err != nil {
		w.metrics.errors.Add(1)
		log.Printf("Error marshaling result: %v", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err = w.redis.LPush(ctx, w.cfg.Redis.ResultsChannel, payload).Err()
	if err != nil {
		w.metrics.errors.Add(1)
		log.Printf("Error reporting result to Redis queue [%s]: %v", w.cfg.Redis.ResultsChannel, err)
		return
	}

	w.metrics.processed.Add(1)
	switch result.Status {
	case "up":
		w.metrics.up.Add(1)
	case "slow":
		w.metrics.slow.Add(1)
	case "down":
		w.metrics.down.Add(1)
	}
}

func (w *Worker) sendHeartbeat(ctx context.Context) {
	hbCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	value := strconv.FormatInt(time.Now().Unix(), 10)
	if err := w.redis.Set(hbCtx, w.cfg.Redis.HeartbeatKey, value, 15*time.Minute).Err(); err != nil {
		log.Printf("Failed to send heartbeat: %v", err)
	}
}
