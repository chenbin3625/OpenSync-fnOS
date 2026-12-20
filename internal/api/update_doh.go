package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	dohQueryTimeout     = 5 * time.Second
	dohBootstrapTimeout = 2 * time.Second
	dohHedgeDelay       = 100 * time.Millisecond
	dohCacheMinTTL      = time.Minute
	dohCacheMaxTTL      = 10 * time.Minute
	dohMaxCacheEntries  = 64
	dohMaxResponseSize  = 64 * 1024
)

type dohProvider struct {
	name   string
	client *http.Client
	url    string
}

func newDoHProvider(name, endpoint string, bootstrapIPs ...string) dohProvider {
	dialer := &net.Dialer{Timeout: dohBootstrapTimeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   4 * time.Second,
		ResponseHeaderTimeout: dohQueryTimeout,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConnsPerHost:   2,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range bootstrapIPs {
				dialCtx, cancel := context.WithTimeout(ctx, dohBootstrapTimeout)
				conn, dialErr := dialer.DialContext(dialCtx, network, net.JoinHostPort(ip, port))
				cancel()
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			if lastErr == nil {
				lastErr = errors.New("no DoH bootstrap address configured")
			}
			return nil, lastErr
		},
	}
	return dohProvider{
		name:   name,
		url:    endpoint,
		client: &http.Client{Transport: transport, Timeout: dohQueryTimeout},
	}
}

func newDoHProviders() []dohProvider {
	return []dohProvider{
		newDoHProvider("AliDNS", "https://dns.alidns.com/resolve", "223.5.5.5", "223.6.6.6"),
		newDoHProvider("DNSPod", "https://doh.pub/dns-query", "1.12.12.12", "120.53.53.53"),
		newDoHProvider("Google", "https://dns.google/resolve", "8.8.8.8", "8.8.4.4"),
		newDoHProvider("Cloudflare", "https://cloudflare-dns.com/dns-query", "1.1.1.1", "1.0.0.1"),
	}
}

type dohCacheEntry struct {
	ips       []net.IP
	expiresAt time.Time
}

type dohFlight struct {
	done chan struct{}
	ips  []net.IP
	err  error
}

type dohResolver struct {
	providers []dohProvider
	mu        sync.Mutex
	cache     map[string]dohCacheEntry
	inflight  map[string]*dohFlight
}

func newDoHResolver() *dohResolver {
	return &dohResolver{
		providers: newDoHProviders(),
		cache:     make(map[string]dohCacheEntry),
		inflight:  make(map[string]*dohFlight),
	}
}

var updateDoHResolver = newDoHResolver()

func (r *dohResolver) closeIdleConnections() {
	for _, p := range r.providers {
		if p.client != nil {
			p.client.CloseIdleConnections()
		}
	}
}

func closeDoHTransports() {
	updateDoHResolver.closeIdleConnections()
}

func (r *dohResolver) pruneCacheLocked(now time.Time) {
	for k, entry := range r.cache {
		if !now.Before(entry.expiresAt) {
			delete(r.cache, k)
		}
	}
	for len(r.cache) >= dohMaxCacheEntries {
		var oldestKey string
		var oldestExp time.Time
		for k, entry := range r.cache {
			if oldestKey == "" || entry.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = entry.expiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(r.cache, oldestKey)
	}
}

func (r *dohResolver) lookup(ctx context.Context, host string) ([]net.IP, error) {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return nil, errors.New("empty host")
	}
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}

	now := time.Now()
	r.mu.Lock()
	if entry, ok := r.cache[host]; ok {
		if now.Before(entry.expiresAt) {
			ips := append([]net.IP(nil), entry.ips...)
			r.mu.Unlock()
			return ips, nil
		}
		delete(r.cache, host)
	}
	if flight, ok := r.inflight[host]; ok {
		r.mu.Unlock()
		select {
		case <-flight.done:
			if flight.err != nil {
				return nil, flight.err
			}
			return append([]net.IP(nil), flight.ips...), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	flight := &dohFlight{done: make(chan struct{})}
	r.inflight[host] = flight
	r.mu.Unlock()

	queryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dohQueryTimeout)
	ips, ttl, err := r.queryHedged(queryCtx, host)
	cancel()

	r.mu.Lock()
	delete(r.inflight, host)
	if err == nil && len(ips) > 0 {
		r.pruneCacheLocked(time.Now())
		r.cache[host] = dohCacheEntry{
			ips:       append([]net.IP(nil), ips...),
			expiresAt: time.Now().Add(ttl),
		}
		flight.ips = append([]net.IP(nil), ips...)
	} else {
		flight.err = err
	}
	close(flight.done)
	r.mu.Unlock()

	if err != nil {
		return nil, err
	}
	return ips, nil
}

func (r *dohResolver) queryHedged(ctx context.Context, host string) ([]net.IP, time.Duration, error) {
	if len(r.providers) == 0 {
		return nil, 0, fmt.Errorf("DoH 解析 %s 失败：未配置 DoH 服务", host)
	}
	queryCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type queryResult struct {
		provider string
		ips      []net.IP
		ttl      time.Duration
		err      error
	}
	results := make(chan queryResult, len(r.providers))
	launched := 0
	launchNext := func() {
		if launched >= len(r.providers) {
			return
		}
		p := r.providers[launched]
		launched++
		go func() {
			ips, ttl, err := p.query(queryCtx, host)
			results <- queryResult{provider: p.name, ips: ips, ttl: ttl, err: err}
		}()
	}

	launchNext()
	timer := time.NewTimer(dohHedgeDelay)
	defer timer.Stop()

	var errs []string
	received := 0
	for received < len(r.providers) {
		var timerCh <-chan time.Time
		if launched < len(r.providers) {
			timerCh = timer.C
		}
		select {
		case result := <-results:
			received++
			if result.err == nil && len(result.ips) > 0 {
				cancel()
				return result.ips, result.ttl, nil
			}
			if result.err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", result.provider, result.err))
			}
			if launched < len(r.providers) {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				launchNext()
				if launched < len(r.providers) {
					timer.Reset(dohHedgeDelay)
				}
			}
		case <-timerCh:
			launchNext()
			if launched < len(r.providers) {
				timer.Reset(dohHedgeDelay)
			}
		case <-ctx.Done():
			errs = append(errs, ctx.Err().Error())
			return nil, 0, fmt.Errorf("DoH 解析 %s 失败：%s", host, strings.Join(errs, "；"))
		}
	}
	return nil, 0, fmt.Errorf("DoH 解析 %s 失败：%s", host, strings.Join(errs, "；"))
}

func (p dohProvider) query(ctx context.Context, host string) ([]net.IP, time.Duration, error) {
	query := url.Values{}
	query.Set("name", host)
	query.Set("type", "A")

	sep := "?"
	if strings.Contains(p.url, "?") {
		sep = "&"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url+sep+query.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/dns-json")
	req.Header.Set("User-Agent", "opensync-doh-update-check")

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, dohMaxResponseSize))
	if err != nil {
		return nil, 0, err
	}
	ips, ttlSec, err := parseDoHAnswer(body)
	if err != nil {
		return nil, 0, err
	}
	ttl := time.Duration(ttlSec) * time.Second
	if ttl < dohCacheMinTTL {
		ttl = dohCacheMinTTL
	}
	if ttl > dohCacheMaxTTL {
		ttl = dohCacheMaxTTL
	}
	return ips, ttl, nil
}

func parseDoHAnswer(body []byte) ([]net.IP, int, error) {
	var payload struct {
		Status int `json:"Status"`
		Answer []struct {
			Type int    `json:"type"`
			TTL  int    `json:"TTL"`
			Data string `json:"data"`
		} `json:"Answer"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, 0, fmt.Errorf("解析 DoH 响应失败：%w", err)
	}
	if payload.Status != 0 {
		return nil, 0, fmt.Errorf("DoH 返回状态码 %d", payload.Status)
	}

	seen := make(map[string]struct{}, len(payload.Answer))
	ips := make([]net.IP, 0, len(payload.Answer))
	minTTL := 0
	for _, answer := range payload.Answer {
		if answer.Type != 1 {
			continue
		}
		ip := net.ParseIP(strings.TrimSpace(answer.Data))
		if ip == nil || ip.To4() == nil {
			continue
		}
		key := ip.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		ips = append(ips, ip)
		if answer.TTL > 0 && (minTTL == 0 || answer.TTL < minTTL) {
			minTTL = answer.TTL
		}
	}
	if len(ips) == 0 {
		return nil, 0, errors.New("DoH 响应中没有 A 记录")
	}
	return ips, minTTL, nil
}

func newUpdateCheckHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip := net.ParseIP(host); ip != nil || strings.EqualFold(host, "localhost") {
				return dialer.DialContext(ctx, network, addr)
			}

			ips, err := updateDoHResolver.lookup(ctx, host)
			if err != nil {
				// DoH 不可用时仍保持直连语义，避免回落到全局代理。
				return dialer.DialContext(ctx, network, addr)
			}
			var lastErr error
			for _, ip := range ips {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			if lastErr == nil {
				lastErr = fmt.Errorf("no address resolved for %s", host)
			}
			return nil, lastErr
		},
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          10,
	}
	return &http.Client{Transport: transport, Timeout: timeout}
}
