package notify

import (
	"fmt"
	"html"
	"strings"
	"time"
)

const resolvedTitlePrefix = "已恢复 · "

// EventLabels maps notification event types to their localized display labels.
var EventLabels = map[string]string{
	"credential_expired":  "认证失败",
	"credential_expiring": "凭据临近到期",
	"remote_error":        "连接异常",
	"task_error":          "同步失败",
	"circuit_open":        "删除待确认",
	"conflicts":           "待处理冲突",
	"capacity":            "空间不足",
	"stale_sync":          "长期未成功",
	"watch_degraded":      "监听降级",
	"backup_failed":       "备份失败",
	"daily_summary":       "每日摘要",
	"test":                "测试通知",
}

// BuildMessage constructs a normalized Message with event label, phase, and severity applied.
func BuildMessage(id, eventType, phase, title, body string, ts time.Time) Message {
	if ts.IsZero() {
		ts = time.Now()
	}
	label := eventDisplayLabel(eventType)
	p := Phase(phase)
	if p == "" {
		p = PhaseOpen
	}

	var sev Severity
	switch {
	case p == PhaseResolved:
		sev = SeverityResolved
		if !strings.HasPrefix(title, resolvedTitlePrefix) {
			title = resolvedTitlePrefix + title
		}
		body = "状态已恢复或不再适用"
	case p == PhaseSummary || p == PhaseTest || eventType == "daily_summary" || eventType == "test":
		sev = SeverityInfo
	case eventType == "credential_expired" || eventType == "capacity" || eventType == "backup_failed":
		sev = SeverityCritical
	default:
		sev = SeverityWarning
	}

	return Message{
		ID:         id,
		EventType:  eventType,
		EventLabel: label,
		Phase:      p,
		Severity:   sev,
		Title:      title,
		Body:       body,
		Timestamp:  ts,
	}
}

// SeverityLabel returns the localized display label for a Severity.
func SeverityLabel(s Severity) string {
	switch s {
	case SeverityCritical:
		return "严重"
	case SeverityWarning:
		return "警告"
	case SeverityResolved:
		return "已恢复"
	case SeverityInfo:
		return "通知"
	default:
		return "通知"
	}
}

// FormatPlainText formats msg as plain text.
func FormatPlainText(msg Message) string {
	if msg.Body == "" {
		return msg.Title
	}
	if msg.Title == "" {
		return msg.Body
	}
	return msg.Title + "\n" + msg.Body
}

// FormatMarkdown formats msg as Markdown with event and severity metadata.
func FormatMarkdown(msg Message) string {
	label := msg.EventLabel
	if label == "" {
		label = eventDisplayLabel(msg.EventType)
	}
	sevLabel := SeverityLabel(msg.Severity)
	if msg.Body == "" {
		return fmt.Sprintf("### %s\n\n> 事件：%s · 级别：%s", msg.Title, label, sevLabel)
	}
	return fmt.Sprintf("### %s\n\n%s\n\n> 事件：%s · 级别：%s", msg.Title, msg.Body, label, sevLabel)
}

// FormatHTML formats msg as escaped HTML safe against tag injection.
func FormatHTML(msg Message) string {
	title := html.EscapeString(msg.Title)
	if msg.Body == "" {
		return "<b>" + title + "</b>"
	}
	return "<b>" + title + "</b>\n" + html.EscapeString(msg.Body)
}

// ApplyKeyword prefixes the title with "[keyword] " if keyword is non-empty
// and neither title nor body already contains keyword.
func ApplyKeyword(msg Message, keyword string) (title, body string) {
	title, body = msg.Title, msg.Body
	kw := strings.TrimSpace(keyword)
	if kw != "" && !strings.Contains(title, kw) && !strings.Contains(body, kw) {
		title = "[" + kw + "] " + title
	}
	return title, body
}

func eventDisplayLabel(eventType string) string {
	if label, ok := EventLabels[eventType]; ok {
		return label
	}
	if eventType != "" {
		return eventType
	}
	return "系统通知"
}
