import { useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Checkbox,
  Input,
  InputNumber,
  Modal,
  Radio,
  RadioGroup,
  Select,
  Space,
  Switch,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import { IconArrowLeft, IconSend } from '@douyinfe/semi-icons';
import {
  operationsApi,
  type NotificationChannelItem,
  type NotificationFieldSchema,
  type NotificationProviderMeta,
} from '../../lib/operationsApi';
import { notify } from '../../lib/notify';
import {
  CATEGORY_LABELS,
  CATEGORY_ORDER,
  CRITICAL_EVENT_KEYS,
  EVENT_GROUPS,
  EVENT_KEYS,
  EVENT_LABELS,
  getChannelVisualMeta,
  parseProxyMode,
  serializeProxyMode,
  type ProxyMode,
} from './NotificationChannelMeta';

const { Text } = Typography;

export interface NotificationChannelModalProps {
  visible: boolean;
  providers: NotificationProviderMeta[];
  editingChannel: NotificationChannelItem | null;
  initialProviderType?: string;
  onCancel: () => void;
  onSaved: () => void;
}

const FIELD_GROUP_ORDER: Array<{ key: string; label: string }> = [
  { key: 'basic', label: '基础配置' },
  { key: 'security', label: '安全与凭据' },
  { key: 'advanced', label: '高级选项' },
];

function parseBool(value: string | undefined): boolean {
  const normalized = (value ?? '').trim().toLowerCase();
  return normalized === 'true' || normalized === '1' || normalized === 'yes' || normalized === 'on';
}

function buildDefaultConfig(
  provider: NotificationProviderMeta | undefined,
  existing?: Record<string, string>,
): Record<string, string> {
  const next: Record<string, string> = existing ? { ...existing } : {};
  if (!provider) return next;
  for (const field of provider.fields) {
    if (field.secret) continue;
    if (next[field.key] !== undefined && next[field.key] !== '') continue;
    if (field.input_type === 'switch') {
      next[field.key] = next[field.key] ?? field.default_value ?? 'false';
    } else if (field.input_type === 'select') {
      next[field.key] = field.default_value ?? field.options?.[0]?.value ?? '';
    } else if (field.default_value !== undefined) {
      next[field.key] = field.default_value;
    } else if (next[field.key] === undefined) {
      next[field.key] = '';
    }
  }
  return next;
}

function makeEventSelection(keys: Iterable<string>): Record<string, boolean> {
  const active = new Set(keys);
  const result: Record<string, boolean> = {};
  for (const key of EVENT_KEYS) {
    result[key] = active.has(key);
  }
  return result;
}

function groupFields(fields: NotificationFieldSchema[]): Array<{ key: string; label: string; fields: NotificationFieldSchema[] }> {
  const knownKeys = new Set(FIELD_GROUP_ORDER.map((g) => g.key));
  const buckets = new Map<string, NotificationFieldSchema[]>();
  for (const g of FIELD_GROUP_ORDER) {
    buckets.set(g.key, []);
  }
  for (const field of fields) {
    const groupKey = field.group && knownKeys.has(field.group) ? field.group : 'basic';
    buckets.get(groupKey)!.push(field);
  }
  return FIELD_GROUP_ORDER.map((g) => ({
    key: g.key,
    label: g.label,
    fields: buckets.get(g.key) ?? [],
  })).filter((g) => g.fields.length > 0);
}

function groupProvidersByCategory(
  providers: NotificationProviderMeta[],
): Array<{ key: string; label: string; providers: NotificationProviderMeta[] }> {
  const buckets = new Map<string, NotificationProviderMeta[]>();
  for (const provider of providers) {
    const cat = provider.category || 'webhook';
    const list = buckets.get(cat);
    if (list) list.push(provider);
    else buckets.set(cat, [provider]);
  }
  const orderedKeys = [
    ...CATEGORY_ORDER,
    ...Array.from(buckets.keys()).filter((k) => !CATEGORY_ORDER.includes(k)),
  ];
  return orderedKeys
    .map((key) => ({
      key,
      label: CATEGORY_LABELS[key] ?? key,
      providers: buckets.get(key) ?? [],
    }))
    .filter((group) => group.providers.length > 0);
}

export function NotificationChannelModal({
  visible,
  providers,
  editingChannel,
  initialProviderType,
  onCancel,
  onSaved,
}: NotificationChannelModalProps) {
  const queryClient = useQueryClient();
  const isEditMode = Boolean(editingChannel);

  const [selectedType, setSelectedType] = useState<string | null>(null);
  const [name, setName] = useState('');
  const [enabled, setEnabled] = useState(true);
  const [config, setConfig] = useState<Record<string, string>>({});
  const [secrets, setSecrets] = useState<Record<string, string>>({});
  const [clearSecrets, setClearSecrets] = useState<Set<string>>(() => new Set());
  const [eventsMode, setEventsMode] = useState<'inherit' | 'custom'>('inherit');
  const [customEvents, setCustomEvents] = useState<Record<string, boolean>>({});
  const [proxyMode, setProxyMode] = useState<ProxyMode>('inherit');
  const [customProxyUrl, setCustomProxyUrl] = useState('');
  const [formError, setFormError] = useState<string | null>(null);
  const [testFeedback, setTestFeedback] = useState<{ type: 'success' | 'danger'; message: string } | null>(null);

  const providerMap = useMemo(
    () => new Map(providers.map((p) => [p.type, p])),
    [providers],
  );

  const selectedProvider = selectedType ? providerMap.get(selectedType) : undefined;
  const categorizedProviders = useMemo(() => groupProvidersByCategory(providers), [providers]);

  const applyCreateDefaults = (provider: NotificationProviderMeta) => {
    setSelectedType(provider.type);
    setName(provider.name);
    setEnabled(true);
    setConfig(buildDefaultConfig(provider));
    setSecrets({});
    setClearSecrets(new Set());
    setEventsMode('inherit');
    setCustomEvents(makeEventSelection([]));
    setProxyMode(
      provider.supports_proxy && provider.default_proxy_mode === 'direct' ? 'direct' : 'inherit',
    );
    setCustomProxyUrl('');
    setFormError(null);
    setTestFeedback(null);
  };

  const hydratedKeyRef = useRef<string | null>(null);

  useEffect(() => {
    if (!visible) {
      hydratedKeyRef.current = null;
      setSelectedType(null);
      setName('');
      setEnabled(true);
      setConfig({});
      setSecrets({});
      setClearSecrets(new Set());
      setEventsMode('inherit');
      setCustomEvents({});
      setProxyMode('inherit');
      setCustomProxyUrl('');
      setFormError(null);
      setTestFeedback(null);
      return;
    }

    const openKey = editingChannel
      ? `edit:${editingChannel.id}`
      : `create:${initialProviderType ?? ''}`;
    if (hydratedKeyRef.current === openKey) return;

    if (editingChannel) {
      const provider = providerMap.get(editingChannel.type);
      setSelectedType(editingChannel.type);
      setName(editingChannel.name);
      setEnabled(Boolean(editingChannel.enabled));
      setConfig(buildDefaultConfig(provider, editingChannel.config));
      setSecrets({});
      setClearSecrets(new Set());
      if (editingChannel.events === null) {
        setEventsMode('inherit');
        setCustomEvents(makeEventSelection([]));
      } else {
        setEventsMode('custom');
        setCustomEvents({ ...editingChannel.events });
      }
      const parsedProxy = parseProxyMode(editingChannel.proxy_url);
      setProxyMode(parsedProxy.mode);
      setCustomProxyUrl(parsedProxy.customUrl);
      setFormError(null);
      setTestFeedback(null);
      hydratedKeyRef.current = openKey;
      return;
    }

    if (initialProviderType) {
      const provider = providerMap.get(initialProviderType);
      if (provider) {
        applyCreateDefaults(provider);
        hydratedKeyRef.current = openKey;
        return;
      }
      setSelectedType(null);
      setFormError(null);
      setTestFeedback(null);
      return;
    }

    setSelectedType(null);
    setName('');
    setEnabled(true);
    setConfig({});
    setSecrets({});
    setClearSecrets(new Set());
    setEventsMode('inherit');
    setCustomEvents(makeEventSelection([]));
    setProxyMode('inherit');
    setCustomProxyUrl('');
    setFormError(null);
    setTestFeedback(null);
    hydratedKeyRef.current = openKey;
  }, [visible, editingChannel, initialProviderType, providerMap, providers.length]);

  const buildPayloadParts = () => {
    const type = selectedProvider?.type ?? editingChannel?.type ?? '';
    const mergedConfig = buildDefaultConfig(selectedProvider, config);
    const configPayload: Record<string, string> = {};
    for (const [k, v] of Object.entries(mergedConfig)) {
      configPayload[k] = typeof v === 'string' ? v : String(v ?? '');
    }
    if (selectedProvider) {
      for (const field of selectedProvider.fields) {
        if (field.secret) continue;
        if (field.input_type === 'text' || field.input_type === 'url') {
          configPayload[field.key] = (configPayload[field.key] ?? '').trim();
        } else if (field.input_type === 'switch') {
          configPayload[field.key] = parseBool(configPayload[field.key]) ? 'true' : 'false';
        }
      }
    }

    const secretsPayload: Record<string, string> = {};
    if (selectedProvider) {
      for (const field of selectedProvider.fields) {
        if (!field.secret) continue;
        if (clearSecrets.has(field.key)) continue;
        const raw = secrets[field.key] ?? '';
        const value = field.input_type === 'password' ? raw : raw.trim();
        if (value.length > 0) {
          secretsPayload[field.key] = value;
        }
      }
    }

    const clearSecretsPayload = Array.from(clearSecrets).filter((key) => !(key in secretsPayload));
    const supportsProxy = selectedProvider?.supports_proxy ?? false;
    const proxyUrl = supportsProxy ? serializeProxyMode(proxyMode, customProxyUrl) : '';

    return { type, configPayload, secretsPayload, clearSecretsPayload, proxyUrl };
  };

  const saveMutation = useMutation({
    mutationFn: async () => {
      const { type, configPayload, secretsPayload, clearSecretsPayload, proxyUrl } = buildPayloadParts();
      const payload = {
        name: name.trim(),
        type,
        enabled,
        config: configPayload,
        ...(Object.keys(secretsPayload).length > 0 ? { secrets: secretsPayload } : {}),
        ...(clearSecretsPayload.length > 0 ? { clear_secrets: clearSecretsPayload } : {}),
        events: eventsMode === 'inherit' ? null : customEvents,
        proxy_url: proxyUrl,
        ...(editingChannel ? { sort_order: editingChannel.sort_order } : {}),
      };
      if (editingChannel) {
        return operationsApi.updateNotificationChannel(editingChannel.id, payload);
      }
      return operationsApi.createNotificationChannel(payload);
    },
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ['notification-channels'] });
      notify.success(isEditMode ? '推送渠道已更新' : '推送渠道已添加');
      onSaved();
    },
    onError: (err) => {
      const message = err instanceof Error ? err.message : '保存推送渠道失败';
      setFormError(message);
      notify.error(message);
    },
  });

  const draftTestMutation = useMutation({
    mutationFn: async () => {
      const { type, configPayload, secretsPayload, clearSecretsPayload, proxyUrl } = buildPayloadParts();
      return operationsApi.testNotificationChannelDraft({
        ...(editingChannel ? { id: editingChannel.id } : {}),
        type,
        config: configPayload,
        ...(Object.keys(secretsPayload).length > 0 ? { secrets: secretsPayload } : {}),
        ...(clearSecretsPayload.length > 0 ? { clear_secrets: clearSecretsPayload } : {}),
        proxy_url: proxyUrl,
      });
    },
    onSuccess: (result) => {
      const message = result.message || '测试消息已发送';
      setTestFeedback({ type: 'success', message });
      notify.success(message);
    },
    onError: (err) => {
      const message = err instanceof Error ? err.message : '发送测试消息失败';
      setTestFeedback({ type: 'danger', message });
      notify.error(message);
    },
  });

  const saving = saveMutation.isPending;
  const testing = draftTestMutation.isPending;
  const busy = saving || testing;

  const isPickerView = !isEditMode && !selectedProvider;
  const fieldGroups = useMemo(
    () => (selectedProvider ? groupFields(selectedProvider.fields) : []),
    [selectedProvider],
  );

  const validateProxy = (): boolean => {
    if (selectedProvider?.supports_proxy && proxyMode === 'custom' && !customProxyUrl.trim()) {
      const message = '请输入自定义代理地址，或切换为直连 / 跟随全局代理';
      setFormError(message);
      notify.error(message);
      return false;
    }
    return true;
  };

  const handleSave = () => {
    setFormError(null);
    if (!selectedProvider && !editingChannel) {
      setFormError('请先选择渠道类型');
      return;
    }
    if (!name.trim()) {
      setFormError('请输入渠道名称');
      return;
    }
    if (!validateProxy()) return;
    saveMutation.mutate();
  };

  const handleDraftTest = () => {
    setFormError(null);
    setTestFeedback(null);
    if (!selectedProvider) {
      setFormError('未找到该渠道的参数定义，无法发送测试消息');
      return;
    }
    if (!validateProxy()) return;
    draftTestMutation.mutate();
  };

  const getNonSecretValue = (field: NotificationFieldSchema): string => {
    if (config[field.key] !== undefined) return config[field.key];
    if (field.input_type === 'switch') return field.default_value ?? 'false';
    if (field.input_type === 'select') return field.default_value ?? field.options?.[0]?.value ?? '';
    return field.default_value ?? '';
  };

  const setConfigValue = (key: string, value: string) => {
    setConfig((prev) => ({ ...prev, [key]: value }));
    setFormError(null);
  };

  const setSecretValue = (key: string, value: string) => {
    setSecrets((prev) => ({ ...prev, [key]: value }));
    if (value.length > 0) {
      setClearSecrets((prev) => {
        if (!prev.has(key)) return prev;
        const next = new Set(prev);
        next.delete(key);
        return next;
      });
    }
    setFormError(null);
  };

  const toggleClearSecret = (key: string, clear: boolean) => {
    setClearSecrets((prev) => {
      const next = new Set(prev);
      if (clear) next.add(key);
      else next.delete(key);
      return next;
    });
    if (clear) {
      setSecrets((prev) => {
        if (!(key in prev)) return prev;
        const next = { ...prev };
        delete next[key];
        return next;
      });
    }
    setFormError(null);
  };

  const renderField = (field: NotificationFieldSchema) => {
    const labelNode = (
      <label className="cs-field-label" style={{ display: 'inline-flex', alignItems: 'center', gap: 4 }}>
        <span>{field.label}</span>
        {field.required && (
          <span style={{ color: 'var(--semi-color-danger)' }} aria-hidden="true">*</span>
        )}
      </label>
    );

    if (field.input_type === 'switch') {
      const checked = parseBool(getNonSecretValue(field));
      return (
        <div key={field.key} className="cs-field">
          <div className="cs-field-header">
            {labelNode}
            <Switch
              aria-label={field.label}
              disabled={busy}
              checked={checked}
              onChange={(nextChecked) => setConfigValue(field.key, nextChecked ? 'true' : 'false')}
            />
          </div>
          {field.help && <Text type="tertiary" size="small">{field.help}</Text>}
        </div>
      );
    }

    if (field.input_type === 'select') {
      return (
        <div key={field.key} className="cs-field">
          {labelNode}
          <Select
            aria-label={field.label}
            style={{ width: '100%' }}
            disabled={busy}
            value={getNonSecretValue(field)}
            optionList={field.options ?? []}
            placeholder={field.placeholder || field.label}
            onChange={(value) => setConfigValue(field.key, value === undefined || value === null ? '' : String(value))}
          />
          {field.help && <Text type="tertiary" size="small">{field.help}</Text>}
        </div>
      );
    }

    if (field.input_type === 'number') {
      const raw = getNonSecretValue(field);
      const parsed = raw === '' ? undefined : Number(raw);
      return (
        <div key={field.key} className="cs-field">
          {labelNode}
          <InputNumber
            aria-label={field.label}
            style={{ width: '100%' }}
            disabled={busy}
            value={parsed !== undefined && Number.isFinite(parsed) ? parsed : undefined}
            placeholder={field.placeholder || field.label}
            onChange={(value) =>
              setConfigValue(
                field.key,
                value === '' || value === null || value === undefined ? '' : String(value),
              )
            }
          />
          {field.help && <Text type="tertiary" size="small">{field.help}</Text>}
        </div>
      );
    }

    if (field.secret || field.input_type === 'password') {
      const hasSaved = Boolean(editingChannel?.secret_status?.[field.key]);
      const markedToClear = hasSaved && clearSecrets.has(field.key);
      const value = field.secret ? (secrets[field.key] ?? '') : getNonSecretValue(field);
      const placeholder = hasSaved && !markedToClear
        ? '已加密保存，留空保留原值'
        : field.placeholder || field.label;

      return (
        <div key={field.key} className="cs-field">
          <div className="cs-field-header">
            {labelNode}
            {hasSaved && !field.required && !markedToClear && (
              <Button
                size="small"
                theme="borderless"
                type="danger"
                disabled={busy}
                onClick={() => toggleClearSecret(field.key, true)}
              >
                清除已保存密钥
              </Button>
            )}
            {hasSaved && !field.required && markedToClear && (
              <Button
                size="small"
                theme="borderless"
                type="primary"
                disabled={busy}
                onClick={() => toggleClearSecret(field.key, false)}
              >
                撤销清除
              </Button>
            )}
          </div>
          <Input
            aria-label={field.label}
            mode="password"
            autoComplete="new-password"
            disabled={busy}
            placeholder={placeholder}
            value={value}
            onChange={(nextVal) =>
              field.secret ? setSecretValue(field.key, nextVal) : setConfigValue(field.key, nextVal)
            }
          />
          {markedToClear && (
            <Text type="warning" size="small">
              保存后将清除已保存的密钥
            </Text>
          )}
          {field.help && <Text type="tertiary" size="small">{field.help}</Text>}
        </div>
      );
    }

    return (
      <div key={field.key} className="cs-field">
        {labelNode}
        <Input
          aria-label={field.label}
          className={field.input_type === 'url' ? 'cs-mono' : undefined}
          disabled={busy}
          placeholder={field.placeholder || field.label}
          value={getNonSecretValue(field)}
          onChange={(nextVal) => setConfigValue(field.key, nextVal)}
        />
        {field.help && <Text type="tertiary" size="small">{field.help}</Text>}
      </div>
    );
  };

  const visual = selectedProvider
    ? getChannelVisualMeta(selectedProvider.type)
    : editingChannel
      ? getChannelVisualMeta(editingChannel.type)
      : null;

  const modalTitle = isPickerView
    ? '添加推送渠道'
    : isEditMode
      ? `编辑渠道 · ${selectedProvider?.name ?? editingChannel?.name ?? editingChannel?.type ?? ''}`
      : `添加 ${selectedProvider?.name ?? ''}`;

  return (
    <Modal
      visible={visible}
      title={modalTitle}
      width={640}
      style={{ maxWidth: 'calc(100vw - 32px)' }}
      bodyStyle={{ maxHeight: '68vh', overflowY: 'auto', paddingTop: 8, paddingBottom: 12 }}
      closable={!busy}
      maskClosable={!busy}
      closeOnEsc={!busy}
      onCancel={busy ? undefined : onCancel}
      footer={
        isPickerView ? (
          <div className="cs-modal-footer">
            <Button theme="borderless" type="tertiary" disabled={busy} onClick={onCancel}>
              取消
            </Button>
          </div>
        ) : (
          <div className="cs-modal-footer">
            <Button
              icon={<IconSend />}
              disabled={busy || !selectedProvider}
              loading={testing}
              onClick={handleDraftTest}
            >
              发送测试消息
            </Button>
            <Space spacing={8}>
              <Button theme="borderless" type="tertiary" disabled={busy} onClick={onCancel}>
                取消
              </Button>
              <Button
                theme="solid"
                type="primary"
                disabled={busy}
                loading={saving}
                onClick={handleSave}
              >
                {isEditMode ? '保存渠道' : '添加渠道'}
              </Button>
            </Space>
          </div>
        )
      }
    >
      {isPickerView ? (
        <Space vertical align="start" spacing={16} style={{ width: '100%' }}>
          {categorizedProviders.length === 0 ? (
            <Text type="secondary">暂无可用的推送渠道类型</Text>
          ) : (
            categorizedProviders.map((group) => (
              <div key={group.key} style={{ width: '100%' }}>
                <Text
                  type="secondary"
                  size="small"
                  strong
                  style={{ display: 'block', marginBottom: 8 }}
                >
                  {group.label}
                </Text>
                <div
                  style={{
                    display: 'grid',
                    gridTemplateColumns: 'repeat(auto-fill, minmax(180px, 1fr))',
                    gap: 10,
                    width: '100%',
                  }}
                >
                  {group.providers.map((provider) => {
                    const meta = getChannelVisualMeta(provider.type);
                    return (
                      <button
                        key={provider.type}
                        type="button"
                        onClick={() => applyCreateDefaults(provider)}
                        style={{
                          display: 'flex',
                          alignItems: 'flex-start',
                          gap: 10,
                          width: '100%',
                          padding: 12,
                          textAlign: 'left',
                          borderRadius: 8,
                          border: '1px solid var(--semi-color-border)',
                          background: 'var(--semi-color-bg-0)',
                          cursor: 'pointer',
                          transition: 'border-color 0.15s ease, background-color 0.15s ease',
                        }}
                      >
                        <div
                          style={{
                            width: 34,
                            height: 34,
                            borderRadius: 8,
                            flexShrink: 0,
                            display: 'flex',
                            alignItems: 'center',
                            justifyContent: 'center',
                            fontWeight: 600,
                            fontSize: 13,
                            color: meta.color,
                            backgroundColor: meta.bg,
                          }}
                        >
                          {meta.short}
                        </div>
                        <div style={{ minWidth: 0, flex: 1 }}>
                          <Text strong style={{ display: 'block', lineHeight: '20px' }}>
                            {provider.name}
                          </Text>
                          <Text
                            type="tertiary"
                            size="small"
                            ellipsis={{ rows: 2 }}
                            style={{ display: 'block', marginTop: 2, lineHeight: '16px' }}
                          >
                            {provider.description}
                          </Text>
                        </div>
                      </button>
                    );
                  })}
                </div>
              </div>
            ))
          )}
        </Space>
      ) : (
        <Space vertical align="start" spacing={16} style={{ width: '100%' }}>
          {/* Provider summary bar */}
          <div
            style={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'space-between',
              gap: 12,
              width: '100%',
              padding: '10px 12px',
              borderRadius: 8,
              backgroundColor: 'var(--semi-color-fill-0)',
              flexWrap: 'wrap',
            }}
          >
            <Space spacing={10} align="center" style={{ minWidth: 0, flex: '1 1 200px' }}>
              {visual && (
                <div
                  style={{
                    width: 32,
                    height: 32,
                    borderRadius: 8,
                    flexShrink: 0,
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'center',
                    fontWeight: 600,
                    fontSize: 12,
                    color: visual.color,
                    backgroundColor: visual.bg,
                  }}
                >
                  {visual.short}
                </div>
              )}
              <div style={{ minWidth: 0 }}>
                <Space spacing={6} wrap>
                  <Text strong>{selectedProvider?.name ?? editingChannel?.type}</Text>
                  {visual && selectedProvider && (
                    <Tag size="small" color={visual.tagColor} type="light">
                      {CATEGORY_LABELS[selectedProvider.category] ?? selectedProvider.category}
                    </Tag>
                  )}
                </Space>
                {selectedProvider?.description && (
                  <Text type="tertiary" size="small" style={{ display: 'block' }}>
                    {selectedProvider.description}
                  </Text>
                )}
              </div>
            </Space>
            {!isEditMode && (
              <Button
                size="small"
                theme="borderless"
                icon={<IconArrowLeft />}
                disabled={busy}
                onClick={() => {
                  setSelectedType(null);
                  setFormError(null);
                  setTestFeedback(null);
                }}
              >
                更换渠道类型
              </Button>
            )}
          </div>

          {!selectedProvider && (
            <Banner
              type="warning"
              fullMode={false}
              closeIcon={null}
              description="未找到当前渠道类型的参数定义，仅可修改名称、启用状态与订阅范围。"
            />
          )}

          {formError && (
            <Banner
              type="danger"
              fullMode={false}
              description={formError}
              onClose={() => setFormError(null)}
            />
          )}

          {testFeedback && (
            <Banner
              type={testFeedback.type}
              fullMode={false}
              description={testFeedback.message}
              onClose={() => setTestFeedback(null)}
            />
          )}

          {/* Basic identity & enabled */}
          <div style={{ width: '100%', display: 'flex', flexDirection: 'column', gap: 12 }}>
            <div className="cs-field">
              <div className="cs-field-header">
                <label className="cs-field-label">
                  <span>渠道名称</span>
                  <span style={{ color: 'var(--semi-color-danger)' }} aria-hidden="true">*</span>
                </label>
                <Space spacing={6}>
                  <Text size="small" type="secondary">启用</Text>
                  <Switch
                    aria-label="启用此渠道"
                    disabled={busy}
                    checked={enabled}
                    onChange={setEnabled}
                  />
                </Space>
              </div>
              <Input
                aria-label="渠道名称"
                disabled={busy}
                placeholder="例如：运维钉钉群 / 个人邮箱"
                value={name}
                onChange={(val) => {
                  setName(val);
                  setFormError(null);
                }}
              />
            </div>
          </div>

          {/* Schema-driven fields grouped */}
          {fieldGroups.map((group) => (
            <div
              key={group.key}
              style={{
                width: '100%',
                display: 'flex',
                flexDirection: 'column',
                gap: 12,
                paddingTop: 12,
                borderTop: '1px solid var(--semi-color-border)',
              }}
            >
              <Text type="secondary" size="small" strong>
                {group.label}
              </Text>
              {group.fields.map((field) => renderField(field))}
            </div>
          ))}

          {/* Event subscription */}
          <div
            style={{
              width: '100%',
              display: 'flex',
              flexDirection: 'column',
              gap: 10,
              paddingTop: 12,
              borderTop: '1px solid var(--semi-color-border)',
            }}
          >
            <div className="cs-field-header">
              <Text type="secondary" size="small" strong>
                事件订阅
              </Text>
              <RadioGroup
                type="button"
                buttonSize="small"
                value={eventsMode}
                disabled={busy}
                onChange={(e) => setEventsMode(e.target.value as 'inherit' | 'custom')}
              >
                <Radio value="inherit">跟随全局事件设置</Radio>
                <Radio value="custom">自定义订阅事件</Radio>
              </RadioGroup>
            </div>
            {eventsMode === 'inherit' ? (
              <Text type="tertiary" size="small">
                将使用「全局推送策略」中勾选的默认事件范围。
              </Text>
            ) : (
              <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
                <Space spacing={6} wrap>
                  <Button
                    size="small"
                    disabled={busy}
                    onClick={() => setCustomEvents(makeEventSelection(EVENT_KEYS))}
                  >
                    全选
                  </Button>
                  <Button
                    size="small"
                    disabled={busy}
                    onClick={() => setCustomEvents(makeEventSelection(CRITICAL_EVENT_KEYS))}
                  >
                    仅严重告警
                  </Button>
                  <Button
                    size="small"
                    disabled={busy}
                    onClick={() => setCustomEvents(makeEventSelection([]))}
                  >
                    清空
                  </Button>
                </Space>
                {EVENT_GROUPS.map((group) => (
                  <div key={group.id} style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                    <Text type="tertiary" size="small">
                      {group.label}
                    </Text>
                    <Space wrap spacing={12}>
                      {group.keys.map((key) => (
                        <Checkbox
                          key={key}
                          disabled={busy}
                          checked={Boolean(customEvents[key])}
                          onChange={(e) => {
                            const checked = Boolean(e.target.checked);
                            setCustomEvents((prev) => ({ ...prev, [key]: checked }));
                          }}
                        >
                          {EVENT_LABELS[key] ?? key}
                        </Checkbox>
                      ))}
                    </Space>
                  </div>
                ))}
              </div>
            )}
          </div>

          {/* Proxy settings */}
          {selectedProvider?.supports_proxy && (
            <div
              style={{
                width: '100%',
                display: 'flex',
                flexDirection: 'column',
                gap: 10,
                paddingTop: 12,
                borderTop: '1px solid var(--semi-color-border)',
              }}
            >
              <div className="cs-field-header">
                <Text type="secondary" size="small" strong>
                  网络代理
                </Text>
                <RadioGroup
                  type="button"
                  buttonSize="small"
                  value={proxyMode}
                  disabled={busy}
                  onChange={(e) => {
                    setProxyMode(e.target.value as ProxyMode);
                    setFormError(null);
                  }}
                >
                  <Radio value="direct">直连</Radio>
                  <Radio value="inherit">跟随全局代理</Radio>
                  <Radio value="custom">自定义代理</Radio>
                </RadioGroup>
              </div>
              {proxyMode === 'custom' && (
                <Input
                  aria-label="自定义代理地址"
                  className="cs-mono"
                  disabled={busy}
                  showClear
                  placeholder="http://127.0.0.1:7890 或 socks5://127.0.0.1:1080"
                  value={customProxyUrl}
                  onChange={(val) => {
                    setCustomProxyUrl(val);
                    setFormError(null);
                  }}
                />
              )}
            </div>
          )}
        </Space>
      )}
    </Modal>
  );
}

export default NotificationChannelModal;
