package notify

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

var (
	registryMu sync.RWMutex
	providers  = make(map[string]Provider)
)

var canonicalOrder = []string{
	"dingtalk",
	"feishu",
	"wecom",
	"wecom_app",
	"telegram",
	"bark",
	"serverchan",
	"pushplus",
	"gotify",
	"ntfy",
	"smtp",
	"webhook",
}

// Register registers a notification provider by its Meta().Type.
// It panics if p is nil or has an empty type.
func Register(p Provider) {
	if p == nil {
		panic("notify: cannot register nil provider")
	}
	channelType := strings.TrimSpace(p.Meta().Type)
	if channelType == "" {
		panic("notify: cannot register provider with empty type")
	}
	registryMu.Lock()
	providers[channelType] = p
	registryMu.Unlock()
}

func unregisterForTest(channelType string) {
	registryMu.Lock()
	delete(providers, strings.TrimSpace(channelType))
	registryMu.Unlock()
}

// Get returns the registered provider for channelType, if present.
func Get(channelType string) (Provider, bool) {
	registryMu.RLock()
	p, ok := providers[strings.TrimSpace(channelType)]
	registryMu.RUnlock()
	return p, ok
}

// ListMeta returns deep-copied metadata for all registered providers in canonical
// display order, followed by any additional providers sorted alphabetically.
func ListMeta() []ProviderMeta {
	registryMu.RLock()
	defer registryMu.RUnlock()

	seen := make(map[string]bool, len(providers))
	out := make([]ProviderMeta, 0, len(providers))
	for _, t := range canonicalOrder {
		if p, ok := providers[t]; ok {
			out = append(out, cloneMeta(p.Meta()))
			seen[t] = true
		}
	}

	extras := make([]string, 0)
	for t := range providers {
		if !seen[t] {
			extras = append(extras, t)
		}
	}
	sort.Strings(extras)
	for _, t := range extras {
		out = append(out, cloneMeta(providers[t].Meta()))
	}
	return out
}

func cloneMeta(m ProviderMeta) ProviderMeta {
	cp := m
	if m.Fields != nil {
		cp.Fields = make([]FieldSchema, len(m.Fields))
		for i, f := range m.Fields {
			fc := f
			if f.Options != nil {
				fc.Options = make([]FieldOption, len(f.Options))
				copy(fc.Options, f.Options)
			}
			cp.Fields[i] = fc
		}
	}
	return cp
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// SecretKeys returns the set of secret field keys defined in meta.
func SecretKeys(meta ProviderMeta) map[string]bool {
	keys := make(map[string]bool)
	for _, f := range meta.Fields {
		if f.Secret {
			keys[f.Key] = true
		}
	}
	return keys
}

// ConfigKeys returns the set of non-secret config field keys defined in meta.
func ConfigKeys(meta ProviderMeta) map[string]bool {
	keys := make(map[string]bool)
	for _, f := range meta.Fields {
		if !f.Secret {
			keys[f.Key] = true
		}
	}
	return keys
}

// FilterMaps strips unknown or misplaced keys from cfg and secrets according to meta
// and rejects any known field value exceeding MaxFieldValueLen bytes.
// Returned maps are always non-nil on success.
func FilterMaps(meta ProviderMeta, cfg, secrets map[string]string) (map[string]string, map[string]string, error) {
	outCfg := make(map[string]string)
	outSecrets := make(map[string]string)
	for _, f := range meta.Fields {
		if f.Secret {
			if v, ok := secrets[f.Key]; ok {
				if len(v) > MaxFieldValueLen {
					return nil, nil, fmt.Errorf("字段 %s 内容过长", fieldDisplayLabel(f))
				}
				outSecrets[f.Key] = v
			}
			continue
		}
		if v, ok := cfg[f.Key]; ok {
			if len(v) > MaxFieldValueLen {
				return nil, nil, fmt.Errorf("字段 %s 内容过长", fieldDisplayLabel(f))
			}
			outCfg[f.Key] = v
		}
	}
	return outCfg, outSecrets, nil
}

// MergeSecrets merges incomingSecrets into oldSecrets for the provider's schema.
// Secrets explicitly listed in clearSecrets are removed when no replacement is supplied.
// If a retained secret has bound config keys whose normalized values changed between
// oldCfg and newCfg, ErrSecretReentryRequired is returned.
func MergeSecrets(p Provider, oldCfg, newCfg, oldSecrets, incomingSecrets map[string]string, clearSecrets []string) (map[string]string, error) {
	if p == nil {
		return nil, errors.New("通知渠道未注册")
	}
	meta := p.Meta()
	normOldCfg, _ := p.Normalize(cloneStringMap(oldCfg), nil)
	normNewCfg, _ := p.Normalize(cloneStringMap(newCfg), nil)
	bindings := p.SecretBindings()

	labels := make(map[string]string, len(meta.Fields))
	for _, f := range meta.Fields {
		labels[f.Key] = fieldDisplayLabel(f)
	}

	clearSet := make(map[string]bool, len(clearSecrets))
	for _, k := range clearSecrets {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			clearSet[trimmed] = true
		}
	}

	merged := make(map[string]string)
	for _, f := range meta.Fields {
		if !f.Secret {
			continue
		}
		secKey := f.Key
		if incomingSecrets[secKey] != "" {
			merged[secKey] = incomingSecrets[secKey]
			continue
		}
		if clearSet[secKey] {
			continue
		}
		if oldSecrets[secKey] == "" {
			continue
		}

		changedLabels := diffBoundLabels(bindings[secKey], normOldCfg, normNewCfg, labels)
		if len(changedLabels) > 0 {
			return nil, fmt.Errorf("%w: 更改 %s 后请重新输入%s",
				ErrSecretReentryRequired,
				strings.Join(changedLabels, "、"),
				fieldDisplayLabel(f),
			)
		}
		merged[secKey] = oldSecrets[secKey]
	}
	return merged, nil
}

// SecretStatus returns a map containing every secret key in meta mapped to whether
// it has a non-empty value in secrets.
func SecretStatus(meta ProviderMeta, secrets map[string]string) map[string]bool {
	status := make(map[string]bool)
	for _, f := range meta.Fields {
		if f.Secret {
			status[f.Key] = secrets[f.Key] != ""
		}
	}
	return status
}

func fieldDisplayLabel(f FieldSchema) string {
	if strings.TrimSpace(f.Label) != "" {
		return f.Label
	}
	return f.Key
}

func diffBoundLabels(boundKeys []string, oldCfg, newCfg, labels map[string]string) []string {
	var changed []string
	seen := make(map[string]bool)
	for _, cfgKey := range boundKeys {
		if oldCfg[cfgKey] == newCfg[cfgKey] {
			continue
		}
		label := labels[cfgKey]
		if label == "" {
			label = cfgKey
		}
		if !seen[label] {
			seen[label] = true
			changed = append(changed, label)
		}
	}
	return changed
}
