package notify

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"
)

const smtpDefaultTimeout = 10 * time.Second

// SMTPProvider delivers notifications via SMTP with TLS or STARTTLS.
type SMTPProvider struct{}

func init() {
	Register(&SMTPProvider{})
}

func (p *SMTPProvider) Meta() ProviderMeta {
	return ProviderMeta{
		Type:             "smtp",
		Name:             "SMTP 邮件",
		Category:         "email",
		Description:      "通过 SMTP（TLS / STARTTLS）发送邮件通知",
		SupportsProxy:    false,
		DefaultProxyMode: "direct",
		Fields: []FieldSchema{
			{
				Key:         "address",
				Label:       "服务器地址",
				InputType:   InputText,
				Required:    true,
				Placeholder: "smtp.example.com:465",
				Group:       "basic",
			},
			{
				Key:          "tls_mode",
				Label:        "TLS 模式",
				InputType:    InputSelect,
				DefaultValue: "auto",
				Options: []FieldOption{
					{Label: "自动（465 直连 TLS，其他 STARTTLS）", Value: "auto"},
					{Label: "强制直连 TLS", Value: "tls"},
					{Label: "强制 STARTTLS", Value: "starttls"},
				},
				Group: "security",
			},
			{
				Key:         "username",
				Label:       "用户名",
				InputType:   InputText,
				Placeholder: "可选，与密码同时填写或同时留空",
				Group:       "security",
			},
			{
				Key:         "password",
				Label:       "密码",
				InputType:   InputPassword,
				Secret:      true,
				Placeholder: "SMTP 密码或授权码",
				Group:       "security",
			},
			{
				Key:         "sender",
				Label:       "发件人地址",
				InputType:   InputText,
				Required:    true,
				Placeholder: "sender@example.com",
				Group:       "basic",
			},
			{
				Key:         "recipient",
				Label:       "收件人地址",
				InputType:   InputText,
				Required:    true,
				Placeholder: "user@example.com（多个用逗号分隔）",
				Group:       "basic",
			},
		},
	}
}

func (p *SMTPProvider) Normalize(cfg, secrets map[string]string) (map[string]string, map[string]string) {
	normCfg := cloneStringMap(cfg)
	normSecrets := cloneStringMap(secrets)

	normCfg["address"] = strings.TrimSpace(normCfg["address"])
	tlsMode := strings.ToLower(strings.TrimSpace(normCfg["tls_mode"]))
	if tlsMode == "" {
		tlsMode = "auto"
	}
	normCfg["tls_mode"] = tlsMode
	normCfg["username"] = strings.TrimSpace(normCfg["username"])
	normCfg["sender"] = strings.TrimSpace(normCfg["sender"])
	normCfg["recipient"] = strings.TrimSpace(normCfg["recipient"])
	return normCfg, normSecrets
}

func (p *SMTPProvider) SecretBindings() map[string][]string {
	return map[string][]string{
		"password": {"address", "username"},
	}
}

func (p *SMTPProvider) Validate(cfg, secrets map[string]string) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)

	if err := ValidateNoCRLF(normCfg["address"], normCfg["username"], normCfg["sender"], normCfg["recipient"]); err != nil {
		return errors.New("SMTP 配置不能包含换行符或空字符")
	}
	host, port, err := net.SplitHostPort(normCfg["address"])
	if err != nil || host == "" || port == "" {
		return errors.New("请输入有效的 SMTP 主机和端口")
	}
	switch normCfg["tls_mode"] {
	case "auto", "tls", "starttls":
	default:
		return errors.New("SMTP TLS 模式无效")
	}
	sender := normCfg["sender"]
	if addr, err := mail.ParseAddress(sender); err != nil || addr.Address != sender {
		return errors.New("请输入有效的发件人邮箱地址")
	}
	if _, err := parseSMTPRecipients(normCfg["recipient"]); err != nil {
		return err
	}
	if (normCfg["username"] == "") != (normSecrets["password"] == "") {
		return errors.New("SMTP 用户名和密码须同时填写")
	}
	return nil
}

func (p *SMTPProvider) Send(ctx context.Context, _ Runtime, cfg, secrets map[string]string, msg Message) error {
	normCfg, normSecrets := p.Normalize(cfg, secrets)
	if err := p.Validate(normCfg, normSecrets); err != nil {
		return err
	}
	recipients, err := parseSMTPRecipients(normCfg["recipient"])
	if err != nil {
		return err
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, smtpDefaultTimeout)
		defer cancel()
	}
	if err := sendSMTPMail(ctx, normCfg, normSecrets, recipients, msg.Title, msg.Body); err != nil {
		return errors.New("SMTP 投递失败，请检查连接、TLS、认证及收发地址")
	}
	return nil
}

func parseSMTPRecipients(raw string) ([]string, error) {
	if err := ValidateNoCRLF(raw); err != nil {
		return nil, errors.New("收件人地址不能包含换行符或空字符")
	}
	parts := strings.Split(raw, ",")
	recipients := make([]string, 0, len(parts))
	for _, p := range parts {
		v := strings.TrimSpace(p)
		if v == "" {
			continue
		}
		addr, err := mail.ParseAddress(v)
		if err != nil || addr.Address != v {
			return nil, errors.New("请输入有效的收件人邮箱地址")
		}
		recipients = append(recipients, v)
	}
	if len(recipients) == 0 {
		return nil, errors.New("请填写至少一个收件人邮箱地址")
	}
	return recipients, nil
}

func sendSMTPMail(ctx context.Context, cfg, secrets map[string]string, recipients []string, subject, body string) error {
	address := cfg["address"]
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	useDirectTLS := cfg["tls_mode"] == "tls" || (cfg["tls_mode"] == "auto" && port == "465")
	conf := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}

	var conn net.Conn
	if useDirectTLS {
		dialer := tls.Dialer{Config: conf}
		conn, err = dialer.DialContext(ctx, "tcp", address)
	} else {
		dialer := net.Dialer{}
		conn, err = dialer.DialContext(ctx, "tcp", address)
	}
	if err != nil {
		return err
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
	}

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer client.Close()

	if !useDirectTLS {
		if err := client.StartTLS(conf); err != nil {
			return err
		}
	}
	if username := cfg["username"]; username != "" {
		if err := client.Auth(smtp.PlainAuth("", username, secrets["password"], host)); err != nil {
			return err
		}
	}
	if err := client.Mail(cfg["sender"]); err != nil {
		return err
	}
	for _, rcpt := range recipients {
		if err := client.Rcpt(rcpt); err != nil {
			return err
		}
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(
		w,
		"From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n%s\r\n",
		cfg["sender"],
		strings.Join(recipients, ", "),
		mime.QEncoding.Encode("utf-8", subject),
		body,
	); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	_ = client.Quit()
	return nil
}
