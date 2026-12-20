package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"strings"
	"time"
)

func validateNotificationChannel(name string, channel notificationChannel) error {
	switch name {
	case "webhook", "wecom":
		if !channel.Enabled && channel.Credential == "" {
			return nil
		}
		u, err := url.Parse(channel.Credential)
		if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
			return errors.New("请输入有效的 HTTP 或 HTTPS 通知地址")
		}
		if name == "wecom" && (u.Scheme != "https" || u.Host != "qyapi.weixin.qq.com" || u.Path != "/cgi-bin/webhook/send" || u.Query().Get("key") == "") {
			return errors.New("请输入企业微信机器人的 HTTPS Webhook 地址")
		}
	case "smtp":
		if !channel.Enabled && channel.Address == "" {
			return nil
		}
		host, port, err := net.SplitHostPort(channel.Address)
		if err != nil || host == "" || port == "" || strings.ContainsAny(channel.Address+channel.Sender+channel.Recipient, "\r\n") {
			return errors.New("请输入 SMTP 主机和端口")
		}
		for _, value := range []string{channel.Sender, channel.Recipient} {
			if address, err := mail.ParseAddress(value); err != nil || address.Address != value {
				return errors.New("请输入有效的发件和收件地址")
			}
		}
		if (channel.Username == "") != (channel.Credential == "") {
			return errors.New("SMTP 用户名和密码须同时填写")
		}
	default:
		return errors.New("不支持的通知渠道")
	}
	return nil
}

func (s *Server) deliverNotification(ctx context.Context, name string, channel notificationChannel, id, title, message string) error {
	channel.Enabled = true
	if err := validateNotificationChannel(name, channel); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if name == "smtp" {
		if err := sendNotificationMail(ctx, channel, title, message); err != nil {
			return errors.New("SMTP 投递失败，请检查连接、TLS、认证及收发地址")
		}
		return nil
	}
	var payload any = map[string]string{"id": id, "title": title, "message": message}
	if name == "wecom" {
		payload = map[string]any{"msgtype": "text", "text": map[string]string{"content": title + "\n" + message}}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, channel.Credential, bytes.NewReader(body))
	if err != nil {
		return errors.New("无法创建通知请求")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", id)
	client := s.notificationHTTP
	if client == nil {
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("通知接收端无法连接")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("通知接收端返回 HTTP %d", resp.StatusCode)
	}
	if name == "wecom" {
		var result struct {
			Code *int `json:"errcode"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&result); err != nil || result.Code == nil || *result.Code != 0 {
			return errors.New("企业微信机器人未接受通知")
		}
	}
	return nil
}

func sendNotificationMail(ctx context.Context, channel notificationChannel, subject, body string) error {
	host, port, _ := net.SplitHostPort(channel.Address)
	conf := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	var conn net.Conn
	var err error
	if port == "465" {
		dialer := tls.Dialer{Config: conf}
		conn, err = dialer.DialContext(ctx, "tcp", channel.Address)
	} else {
		dialer := net.Dialer{}
		conn, err = dialer.DialContext(ctx, "tcp", channel.Address)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer client.Close()
	if port != "465" {
		if err := client.StartTLS(conf); err != nil {
			return err
		}
	}
	if channel.Username != "" {
		if err := client.Auth(smtp.PlainAuth("", channel.Username, channel.Credential, host)); err != nil {
			return err
		}
	}
	if err := client.Mail(channel.Sender); err != nil {
		return err
	}
	if err := client.Rcpt(channel.Recipient); err != nil {
		return err
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n%s\r\n", channel.Sender, channel.Recipient, mime.QEncoding.Encode("utf-8", subject), body); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	_ = client.Quit()
	return nil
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
			settings, err := s.loadNotificationSettings(loopCtx)
			if err != nil {
				if loopCtx.Err() == nil {
					slog.Warn("notification settings load failed", "err", err)
				}
			} else if err := s.refreshPersistentAlertsWithSettings(loopCtx, settings); err != nil && loopCtx.Err() == nil {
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

func notificationChannels(settings notificationSettings, eventType string) []string {
	var channels []string
	if settings.Enabled && settings.Events[eventType] {
		for name, channel := range settings.Channels {
			if channel.Enabled {
				channels = append(channels, name)
			}
		}
	}
	return channels
}

func (s *Server) flushNotificationDeliveries(ctx context.Context) error {
	settings, err := s.loadNotificationSettings(ctx)
	if err != nil {
		return err
	}
	jobs, err := s.store.DueNotificationDeliveries(ctx, time.Now().Unix())
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return err
		}
		channel := settings.Channels[job.Channel]
		var next int64
		var failure string
		if settings.Enabled && settings.Events[job.EventType] && channel.Enabled {
			title, message := job.Title, job.Message
			if job.Phase == "resolved" {
				title, message = "已恢复 · "+title, "状态已恢复或不再适用"
			}
			if err := s.deliverNotification(ctx, job.Channel, channel, job.EventID+"-"+job.Phase, title, message); err != nil {
				failure = err.Error()
				next = time.Now().Add(time.Minute * time.Duration(1<<min(job.Attempts, 8))).Unix()
			}
		}
		if err := s.store.FinishNotificationDelivery(ctx, job, next, failure); err != nil {
			return err
		}
	}
	return nil
}
