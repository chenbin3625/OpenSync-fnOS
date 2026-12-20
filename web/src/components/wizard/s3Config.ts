import type { S3VerifyPayload } from '../../lib/api';

export type S3ForcePathStyleDefault = 'true' | 'false' | '';
export type S3ListVersionDefault = 'auto' | '1' | '2';
export type S3EtagMd5Default = 'auto' | 'true' | 'false';

export interface S3ProviderPreset {
  value: string;
  label: string;
  endpointHint: string;
  regionDefault: string;
  endpointRequired: boolean;
  forcePathStyleDefault: S3ForcePathStyleDefault;
  listVersionDefault: S3ListVersionDefault;
  disableHttp2Default: boolean;
  etagMd5Default: S3EtagMd5Default;
  note: string;
}

export const S3_PROVIDER_PRESETS: S3ProviderPreset[] = [
  {
    value: 'AWS',
    label: 'AWS S3',
    endpointHint: '留空使用标准 AWS 节点（s3.<region>.amazonaws.com）',
    regionDefault: 'us-east-1',
    endpointRequired: false,
    forcePathStyleDefault: 'false',
    listVersionDefault: '2',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: 'AWS 默认使用 Virtual-Host 寻址，列表接口默认使用 V2。',
  },
  {
    value: 'Cloudflare',
    label: 'Cloudflare R2',
    endpointHint: 'https://<account_id>.r2.cloudflarestorage.com',
    regionDefault: 'auto',
    endpointRequired: true,
    forcePathStyleDefault: 'true',
    listVersionDefault: '2',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: 'Cloudflare R2 使用固定 Endpoint，Region 填 auto。',
  },
  {
    value: 'Minio',
    label: 'MinIO / 自建对象存储',
    endpointHint: 'http://192.168.1.100:9000',
    regionDefault: 'us-east-1',
    endpointRequired: true,
    forcePathStyleDefault: 'true',
    listVersionDefault: '2',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: '局域网自建 MinIO 通常使用 Path-Style，自签名证书可按需开启跳过校验。',
  },
  {
    value: 'Alibaba',
    label: '阿里云 OSS',
    endpointHint: 'https://oss-cn-hangzhou.aliyuncs.com',
    regionDefault: 'oss-cn-hangzhou',
    endpointRequired: true,
    forcePathStyleDefault: 'false',
    listVersionDefault: '2',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: '阿里云 OSS 建议使用 Virtual-Host 寻址。',
  },
  {
    value: 'TencentCOS',
    label: '腾讯云 COS',
    endpointHint: 'https://cos.ap-guangzhou.myqcloud.com',
    regionDefault: 'ap-guangzhou',
    endpointRequired: true,
    forcePathStyleDefault: 'false',
    listVersionDefault: '1',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: '腾讯云 COS 建议使用 V1 列表接口与 Virtual-Host 寻址。',
  },
  {
    value: 'Backblaze',
    label: 'Backblaze B2',
    endpointHint: 'https://s3.us-west-004.backblazeb2.com',
    regionDefault: 'us-west-004',
    endpointRequired: true,
    forcePathStyleDefault: 'false',
    listVersionDefault: '2',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: 'Backblaze B2 的 Region 必须与 Endpoint 中的区域一致。',
  },
  {
    value: 'Ceph',
    label: 'Ceph RGW',
    endpointHint: 'https://s3.example.com',
    regionDefault: 'us-east-1',
    endpointRequired: true,
    forcePathStyleDefault: 'true',
    listVersionDefault: '1',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: 'Ceph RGW 通常使用 Path-Style，旧集群优先使用 V1 列表接口。',
  },
  {
    value: 'SeaweedFS',
    label: 'SeaweedFS',
    endpointHint: 'http://192.168.1.100:8333',
    regionDefault: 'us-east-1',
    endpointRequired: true,
    forcePathStyleDefault: 'true',
    listVersionDefault: '1',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: 'SeaweedFS 的 S3 网关通常使用 Path-Style 与 V1 列表接口。',
  },
  {
    value: 'Garage',
    label: 'Garage',
    endpointHint: 'http://192.168.1.100:3900',
    regionDefault: 'garage',
    endpointRequired: true,
    forcePathStyleDefault: 'true',
    listVersionDefault: '2',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: 'Garage 的 Region 必须与 garage.toml 中的 s3_region 完全一致。',
  },
  {
    value: 'RustFS',
    label: 'RustFS',
    endpointHint: 'http://192.168.1.100:9000',
    regionDefault: 'us-east-1',
    endpointRequired: true,
    forcePathStyleDefault: 'true',
    listVersionDefault: '2',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: 'RustFS 默认使用 Path-Style 与 V2 列表接口。',
  },
  {
    value: 'HuaweiOBS',
    label: '华为云 OBS',
    endpointHint: 'https://obs.cn-north-4.myhuaweicloud.com',
    regionDefault: 'cn-north-4',
    endpointRequired: true,
    forcePathStyleDefault: 'false',
    listVersionDefault: '1',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: '华为云并行文件系统（PFS）请使用 V1 列表接口。',
  },
  {
    value: 'VolcengineTOS',
    label: '火山引擎 TOS',
    endpointHint: 'https://tos-s3-cn-beijing.volces.com',
    regionDefault: 'cn-beijing',
    endpointRequired: true,
    forcePathStyleDefault: 'false',
    listVersionDefault: '2',
    disableHttp2Default: true,
    etagMd5Default: 'auto',
    note: '官方 rclone 指南要求禁用 HTTP/2。',
  },
  {
    value: 'Other',
    label: '其他 S3 兼容',
    endpointHint: 'https://s3.example.com',
    regionDefault: 'us-east-1',
    endpointRequired: true,
    forcePathStyleDefault: 'true',
    listVersionDefault: 'auto',
    disableHttp2Default: false,
    etagMd5Default: 'auto',
    note: '未知厂商按通用 S3 兼容配置处理，请按服务端文档调整列表版本与寻址方式。',
  },
];

const OTHER_PRESET = S3_PROVIDER_PRESETS[S3_PROVIDER_PRESETS.length - 1];

const S3_PROVIDER_ALIASES: Record<string, string> = {
  aws: 'AWS',
  awss3: 'AWS',
  amazon: 'AWS',
  amazons3: 'AWS',
  cloudflare: 'Cloudflare',
  r2: 'Cloudflare',
  cloudflarer2: 'Cloudflare',
  minio: 'Minio',
  alibaba: 'Alibaba',
  aliyun: 'Alibaba',
  aliyunoss: 'Alibaba',
  oss: 'Alibaba',
  tencent: 'TencentCOS',
  tencentcos: 'TencentCOS',
  cos: 'TencentCOS',
  backblaze: 'Backblaze',
  b2: 'Backblaze',
  backblazeb2: 'Backblaze',
  ceph: 'Ceph',
  cephrgw: 'Ceph',
  seaweed: 'SeaweedFS',
  seaweedfs: 'SeaweedFS',
  garage: 'Garage',
  rustfs: 'RustFS',
  huawei: 'HuaweiOBS',
  huaweiobs: 'HuaweiOBS',
  obs: 'HuaweiOBS',
  volc: 'VolcengineTOS',
  volcengine: 'VolcengineTOS',
  volcenginetos: 'VolcengineTOS',
  tos: 'VolcengineTOS',
  other: 'Other',
};

export function s3PresetFor(provider: string): S3ProviderPreset {
  const exact = S3_PROVIDER_PRESETS.find((preset) => preset.value === provider);
  if (exact) return exact;
  const normalized = provider.trim().toLowerCase().replace(/[\s_-]+/g, '');
  const canonical = S3_PROVIDER_ALIASES[normalized];
  if (canonical) {
    const matched = S3_PROVIDER_PRESETS.find((preset) => preset.value === canonical);
    if (matched) return matched;
  }
  return {
    ...OTHER_PRESET,
    value: provider,
  };
}

export interface S3ConfigState {
  s3Provider: string;
  s3Endpoint: string;
  s3Region: string;
  s3Bucket: string;
  s3AccessKeyId: string;
  s3SecretAccessKey: string;
  s3SessionToken: string;
  s3UserAgentSuffix: string;
  s3ForcePathStyle: string;
  s3ListVersion: S3ListVersionDefault;
  s3DisableHttp2: boolean;
  s3EtagMd5: S3EtagMd5Default;
  s3ChunkSize: string;
  s3StorageClass: string;
  s3Sse: string;
  s3Insecure: boolean;
}

export type S3PresetPatch = Partial<
  Pick<
    S3ConfigState,
    | 's3Provider'
    | 's3Endpoint'
    | 's3Region'
    | 's3ForcePathStyle'
    | 's3ListVersion'
    | 's3DisableHttp2'
    | 's3EtagMd5'
  >
>;

export function applyS3PresetPatch(
  nextProvider: string,
): S3PresetPatch {
  const preset = s3PresetFor(nextProvider);
  return {
    s3Provider: nextProvider,
    s3Endpoint: '',
    s3Region: preset.regionDefault,
    s3ForcePathStyle: preset.forcePathStyleDefault,
    s3ListVersion: preset.listVersionDefault,
    s3DisableHttp2: preset.disableHttp2Default,
    s3EtagMd5: preset.etagMd5Default,
  };
}

function normalizeListVersion(value: string): S3ListVersionDefault {
  return value === '1' || value === '2' ? value : 'auto';
}

function normalizeEtagMd5(value: string): S3EtagMd5Default {
  return value === 'true' || value === 'false' ? value : 'auto';
}

export function buildS3Config(
  state: S3ConfigState,
  isEdit: boolean,
): { config: Record<string, string> } | { error: string } {
  const provider = state.s3Provider.trim() || 'AWS';
  const preset = s3PresetFor(provider);
  const endpoint = state.s3Endpoint.trim();
  const region = state.s3Region.trim() || preset.regionDefault;
  const bucket = state.s3Bucket.trim();
  const accessKeyId = state.s3AccessKeyId.trim();

  if (preset.endpointRequired && !endpoint) {
    return { error: '非 AWS S3 厂商请填写 Endpoint URL' };
  }
  if (!bucket) return { error: '请填写 S3 存储桶名称 (Bucket)' };
  if (!accessKeyId) return { error: '请填写 Access Key ID' };
  if (!isEdit && !state.s3SecretAccessKey) {
    return { error: '请填写 Secret Access Key' };
  }

  const config: Record<string, string> = {
    provider,
    region,
    bucket,
    access_key_id: accessKeyId,
    user_agent_suffix: state.s3UserAgentSuffix.trim(),
    list_version: normalizeListVersion(state.s3ListVersion),
    disable_http2: state.s3DisableHttp2 ? 'true' : 'false',
    etag_md5: normalizeEtagMd5(state.s3EtagMd5),
    chunk_size: state.s3ChunkSize.trim() || '8M',
    insecure_skip_verify: state.s3Insecure ? 'true' : 'false',
  };
  if (endpoint) config.endpoint = endpoint;
  if (state.s3SecretAccessKey) config.secret_access_key = state.s3SecretAccessKey;
  if (state.s3SessionToken.trim()) config.session_token = state.s3SessionToken.trim();
  config.force_path_style = state.s3ForcePathStyle;
  if (isEdit || state.s3StorageClass.trim()) config.storage_class = state.s3StorageClass.trim();
  if (isEdit || state.s3Sse.trim()) config.server_side_encryption = state.s3Sse.trim();
  return { config };
}

export function buildS3VerifyPayload(state: S3ConfigState, proxyUrl = ''): S3VerifyPayload {
  const provider = state.s3Provider.trim() || 'AWS';
  const preset = s3PresetFor(provider);
  return {
    provider: provider || undefined,
    endpoint: state.s3Endpoint.trim() || undefined,
    region: state.s3Region.trim() || preset.regionDefault || undefined,
    bucket: state.s3Bucket.trim(),
    access_key_id: state.s3AccessKeyId.trim(),
    secret_access_key: state.s3SecretAccessKey,
    session_token: state.s3SessionToken.trim() || undefined,
    user_agent_suffix: state.s3UserAgentSuffix.trim(),
    force_path_style: state.s3ForcePathStyle || undefined,
    list_version: normalizeListVersion(state.s3ListVersion),
    disable_http2: state.s3DisableHttp2,
    insecure_skip_verify: state.s3Insecure,
    proxy_url: proxyUrl.trim() || undefined,
  };
}
