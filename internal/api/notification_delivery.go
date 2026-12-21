package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/notify"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const (
	maxNotificationDeliveryAttempts = 12
	maxConcurrentDeliveries         = 4
)

func (s *Server) notifyClientForProxy(proxyURL string) (*http.Client, error) {
	// Preserve test hooks that replace s.notificationHTTP directly.
	if s.notificationHTTP != nil && s.notificationHTTP != s.defaultNotifyHTTP {
		return s.notificationHTTP, nil
	}
	if s.notifyPool == nil {
		return nil, errors.New("通知 HTTP 客户端未初始化")
	}
	return s.notifyPool.ClientForProxy(proxyURL)
}

func (s *Server) deliverToChannel(ctx context.Context, ch store.NotificationChannelRecord, msg notify.Message) error {
	p, ok := notify.Get(ch.Type)
	if !ok {
		return errors.New("不支持的通知渠道")
	}
	cfg, secrets := p.Normalize(ch.Config, ch.Secrets)
	if err := p.Validate(cfg, secrets); err != nil {
		return err
	}
	var (
		client *http.Client
		err    error
	)
	if p.Meta().SupportsProxy {
		resolved := s.resolveProxy(ctx, ch.ProxyURL)
		client, err = s.notifyClientForProxy(resolved)
		if err != nil {
			return err
		}
	}
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return p.Send(sendCtx, notify.Runtime{HTTPClient: client}, cfg, secrets, msg)
}

func channelWantsEvent(settings store.NotificationGlobalSettings, ch store.NotificationChannelRecord, eventType string) bool {
	if !settings.Enabled || !ch.Enabled {
		return false
	}
	if ch.Events == nil {
		return settings.Events[eventType]
	}
	return ch.Events[eventType]
}

func resolveNotificationChannels(settings store.NotificationGlobalSettings, channels []store.NotificationChannelRecord, eventType string) []string {
	if !settings.Enabled {
		return nil
	}
	var ids []string
	for _, ch := range channels {
		if channelWantsEvent(settings, ch, eventType) {
			ids = append(ids, ch.ID)
		}
	}
	return ids
}

// Broadcast preserves the live stream and wakes the durable state collector.
func (s *Server) Broadcast(eventType string, payload any) {
	if s.wsHub != nil {
		s.wsHub.Broadcast(eventType, payload)
	}
	switch eventType {
	case "task.state", "remote.alert", "system.alert", "conflict.new":
		select {
		case s.notificationWake <- struct{}{}:
		default:
		}
	}
}

const notificationDebounceWindow = 1500 * time.Millisecond

func (s *Server) StartNotificationLoop(ctx context.Context) {
	loopCtx, cancel := s.loopContext(ctx)
	deliveryWake := make(chan struct{}, 1)

	s.bgWG.Add(2)
	go func() {
		defer s.bgWG.Done()
		for {
			if err := s.flushNotificationDeliveries(loopCtx); err != nil && loopCtx.Err() == nil {
				slog.Warn("notification delivery queue update failed", "err", err)
			}
			select {
			case <-loopCtx.Done():
				return
			case <-deliveryWake:
			}
		}
	}()

	go func() {
		defer s.bgWG.Done()
		defer cancel()
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		for loopCtx.Err() == nil {
			if err := s.ensureNotificationV2(loopCtx); err != nil {
				if loopCtx.Err() == nil {
					slog.Warn("notification v2 migration failed", "err", err)
				}
			} else if settings, err := s.store.GetNotificationGlobalSettings(loopCtx); err != nil {
				if loopCtx.Err() == nil {
					slog.Warn("notification settings load failed", "err", err)
				}
			} else if channels, err := s.store.ListNotificationChannels(loopCtx, s.cipher); err != nil {
				if loopCtx.Err() == nil {
					slog.Warn("notification channels load failed", "err", err)
				}
			} else if err := s.refreshPersistentAlertsWithSettings(loopCtx, settings, channels); err != nil && loopCtx.Err() == nil {
				slog.Warn("notification state refresh failed", "err", err)
			}
			select {
			case deliveryWake <- struct{}{}:
			default:
			}
			select {
			case <-loopCtx.Done():
				return
			case <-tick.C:
			case <-s.notificationWake:
				// Debounce bursts of task/remote state transitions into a single evaluation pass.
				debounce := time.NewTimer(notificationDebounceWindow)
				select {
				case <-loopCtx.Done():
					debounce.Stop()
					return
				case <-debounce.C:
				}
			}
		}
	}()
}

func (s *Server) flushNotificationDeliveries(ctx context.Context) error {
	if err := s.ensureNotificationV2(ctx); err != nil {
		return err
	}
	settings, err := s.store.GetNotificationGlobalSettings(ctx)
	if err != nil {
		return err
	}
	channels, err := s.store.ListNotificationChannels(ctx, s.cipher)
	if err != nil {
		return err
	}
	channelByID := make(map[string]store.NotificationChannelRecord, len(channels))
	for _, ch := range channels {
		channelByID[ch.ID] = ch
	}
	jobs, err := s.store.DueNotificationDeliveries(ctx, time.Now().Unix())
	if err != nil {
		return err
	}
	if len(jobs) == 0 {
		return nil
	}

	// Group jobs by channel so deliveries to the same channel run strictly sequentially
	// while distinct channels execute concurrently up to maxConcurrentDeliveries.
	grouped := make(map[string][]store.NotificationDelivery)
	order := make([]string, 0)
	for _, job := range jobs {
		if _, exists := grouped[job.Channel]; !exists {
			order = append(order, job.Channel)
		}
		grouped[job.Channel] = append(grouped[job.Channel], job)
	}

	sem := make(chan struct{}, maxConcurrentDeliveries)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(e error) {
		if e == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		errMu.Unlock()
	}

	for _, channelID := range order {
		if err := ctx.Err(); err != nil {
			recordErr(err)
			break
		}
		chJobs := grouped[channelID]
		ch, chExists := channelByID[channelID]
		wg.Add(1)
		sem <- struct{}{}
		go func(chJobs []store.NotificationDelivery, ch store.NotificationChannelRecord, chExists bool) {
			defer wg.Done()
			defer func() { <-sem }()
			for _, job := range chJobs {
				if err := ctx.Err(); err != nil {
					recordErr(err)
					return
				}
				if !settings.Enabled || !chExists || !channelWantsEvent(settings, ch, job.EventType) {
					if err := s.store.FinishNotificationDelivery(ctx, job, 0, ""); err != nil {
						recordErr(err)
						return
					}
					continue
				}
				msg := notify.BuildMessage(job.EventID+"-"+job.Phase, job.EventType, job.Phase, job.Title, job.Message, time.Now())
				sendErr := s.deliverToChannel(ctx, ch, msg)
				nowTS := time.Now().Unix()
				if sendErr == nil {
					if err := s.store.FinishNotificationDelivery(ctx, job, 0, ""); err != nil {
						recordErr(err)
						return
					}
					if err := s.store.RecordNotificationChannelHealth(ctx, ch.ID, true, "", nowTS); err != nil {
						recordErr(err)
					}
					continue
				}
				failure := notify.ClampErrorMessage(sendErr.Error(), 256)
				nextAttempts := job.Attempts + 1
				var nextDue int64
				if nextAttempts < maxNotificationDeliveryAttempts {
					nextDue = time.Now().Add(time.Minute * time.Duration(1<<min(job.Attempts, 8))).Unix()
				}
				if err := s.store.FinishNotificationDelivery(ctx, job, nextDue, failure); err != nil {
					recordErr(err)
					return
				}
				if err := s.store.RecordNotificationChannelHealth(ctx, ch.ID, false, failure, nowTS); err != nil {
					recordErr(err)
				}
			}
		}(chJobs, ch, chExists)
	}
	wg.Wait()
	return firstErr
}
