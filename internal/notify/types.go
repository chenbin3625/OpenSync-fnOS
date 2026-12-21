package notify

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// Phase describes the lifecycle phase of a notification message.
type Phase string

const (
	PhaseOpen     Phase = "open"
	PhaseResolved Phase = "resolved"
	PhaseSummary  Phase = "summary"
	PhaseTest     Phase = "test"
)

// Severity describes the urgency level of a notification message.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityWarning  Severity = "warning"
	SeverityResolved Severity = "resolved"
	SeverityInfo     Severity = "info"
)

// Message is the normalized notification payload passed to providers.
type Message struct {
	ID         string
	EventType  string
	EventLabel string
	Phase      Phase
	Severity   Severity
	Title      string
	Body       string
	Timestamp  time.Time
}

// FieldInputType describes the UI input control for a provider schema field.
type FieldInputType string

const (
	InputText     FieldInputType = "text"
	InputPassword FieldInputType = "password"
	InputURL      FieldInputType = "url"
	InputSelect   FieldInputType = "select"
	InputSwitch   FieldInputType = "switch"
	InputNumber   FieldInputType = "number"
)

// FieldOption represents a selectable value for InputSelect fields.
type FieldOption struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// FieldSchema describes a single configuration or secret field of a provider.
type FieldSchema struct {
	Key          string         `json:"key"`
	Label        string         `json:"label"`
	InputType    FieldInputType `json:"input_type"`
	Secret       bool           `json:"secret"`
	Required     bool           `json:"required"`
	DefaultValue string         `json:"default_value,omitempty"`
	Placeholder  string         `json:"placeholder,omitempty"`
	Help         string         `json:"help,omitempty"`
	Options      []FieldOption  `json:"options,omitempty"`
	Group        string         `json:"group,omitempty"`
}

// ProviderMeta describes static metadata and field schema for a notification provider.
type ProviderMeta struct {
	Type             string        `json:"type"`
	Name             string        `json:"name"`
	Category         string        `json:"category"`
	Description      string        `json:"description"`
	SupportsProxy    bool          `json:"supports_proxy"`
	DefaultProxyMode string        `json:"default_proxy_mode"`
	Fields           []FieldSchema `json:"fields"`
}

// Runtime carries execution-scoped dependencies supplied to Provider.Send.
type Runtime struct {
	HTTPClient *http.Client
}

// Provider defines the contract implemented by each notification channel driver.
type Provider interface {
	Meta() ProviderMeta
	Normalize(cfg, secrets map[string]string) (normCfg, normSecrets map[string]string)
	Validate(cfg, secrets map[string]string) error
	SecretBindings() map[string][]string
	Send(ctx context.Context, rt Runtime, cfg, secrets map[string]string, msg Message) error
}

// ErrSecretReentryRequired is returned when a config field bound to a stored
// secret changes and the caller neither re-entered nor explicitly cleared the secret.
var ErrSecretReentryRequired = errors.New("secret reentry required")

// MaxFieldValueLen is the maximum allowed byte length for any config or secret field value.
const MaxFieldValueLen = 4096
