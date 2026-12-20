import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  S3_PROVIDER_PRESETS,
  applyS3PresetPatch,
  buildS3Config,
  buildS3VerifyPayload,
  s3PresetFor,
} from '../src/components/wizard/s3Config.ts';

const baseState = {
  s3Provider: 'AWS',
  s3Endpoint: '',
  s3Region: 'us-east-1',
  s3Bucket: 'test-bucket',
  s3AccessKeyId: 'test-access-key',
  s3SecretAccessKey: 'test-secret',
  s3SessionToken: '',
  s3UserAgentSuffix: '',
  s3ForcePathStyle: 'false',
  s3ListVersion: '2',
  s3DisableHttp2: false,
  s3EtagMd5: 'auto',
  s3ChunkSize: '8M',
  s3StorageClass: '',
  s3Sse: '',
  s3Insecure: false,
};

test('exposes all 13 S3 provider presets', () => {
  assert.equal(S3_PROVIDER_PRESETS.length, 13);
});

test('Garage defaults to region garage, path style and ListObjects V2', () => {
  const preset = s3PresetFor('Garage');
  assert.equal(preset.regionDefault, 'garage');
  assert.equal(preset.forcePathStyleDefault, 'true');
  assert.equal(preset.listVersionDefault, '2');

  const patch = applyS3PresetPatch('Garage');
  assert.equal(patch.s3Endpoint, '');
  assert.equal(patch.s3Region, 'garage');
  assert.equal(patch.s3ForcePathStyle, 'true');
  assert.equal(patch.s3ListVersion, '2');
});

test('Volcengine TOS defaults to disabling HTTP/2', () => {
  const preset = s3PresetFor('VolcengineTOS');
  assert.equal(preset.disableHttp2Default, true);
  assert.match(preset.note, /rclone.*HTTP\/2/i);

  const patch = applyS3PresetPatch('VolcengineTOS');
  assert.equal(patch.s3DisableHttp2, true);
});

test('Ceph, Huawei OBS and Tencent COS default to ListObjects V1', () => {
  for (const provider of ['Ceph', 'HuaweiOBS', 'TencentCOS']) {
    assert.equal(s3PresetFor(provider).listVersionDefault, '1', provider);
  }
});

test('non-AWS providers require an endpoint', () => {
  const result = buildS3Config(
    { ...baseState, s3Provider: 'Minio', s3Endpoint: '' },
    false,
  );
  assert.equal('error' in result, true);
  assert.match(result.error, /Endpoint URL/);
});

test('edit mode keeps an existing endpoint and secret when fields are unchanged', () => {
  const result = buildS3Config(
    {
      ...baseState,
      s3Provider: 'Minio',
      s3Endpoint: 'http://minio.local:9000',
      s3SecretAccessKey: 'existing-secret',
    },
    true,
  );
  assert.equal('config' in result, true);
  assert.equal(result.config.endpoint, 'http://minio.local:9000');
  assert.equal(result.config.secret_access_key, 'existing-secret');
});

test('edit mode omits blank endpoint and secret so saved values are preserved', () => {
  const result = buildS3Config(
    {
      ...baseState,
      s3Provider: 'AWS',
      s3Endpoint: '',
      s3SecretAccessKey: '',
    },
    true,
  );
  assert.equal('config' in result, true);
  assert.equal(Object.hasOwn(result.config, 'endpoint'), false);
  assert.equal(Object.hasOwn(result.config, 'secret_access_key'), false);
});

test('unknown providers keep their original value with Other defaults', () => {
  const preset = s3PresetFor('AcmeS3');
  assert.equal(preset.value, 'AcmeS3');
  assert.equal(preset.regionDefault, 'us-east-1');
  assert.equal(preset.forcePathStyleDefault, 'true');

  const patch = applyS3PresetPatch('AcmeS3');
  assert.equal(patch.s3Provider, 'AcmeS3');

  const result = buildS3Config(
    {
      ...baseState,
      s3Provider: 'AcmeS3',
      s3Endpoint: 'https://s3.acme.example',
    },
    false,
  );
  assert.equal('config' in result, true);
  assert.equal(result.config.provider, 'AcmeS3');
});

test('explicit auto path style is preserved instead of being replaced by preset defaults', () => {
  const result = buildS3Config(
    {
      ...baseState,
      s3Provider: 'Minio',
      s3Endpoint: 'http://minio.local:9000',
      s3ForcePathStyle: '',
    },
    true,
  );
  assert.equal('config' in result, true);
  assert.equal(result.config.force_path_style, '');
});

test('S3 verify payload carries list and HTTP/2 compatibility options', () => {
  const payload = buildS3VerifyPayload(
    {
      ...baseState,
      s3Provider: 'VolcengineTOS',
      s3Endpoint: 'https://tos-s3-cn-beijing.volces.com',
      s3Region: 'cn-beijing',
      s3DisableHttp2: true,
    },
    'http://127.0.0.1:7890',
  );
  assert.equal(payload.list_version, '2');
  assert.equal(payload.disable_http2, true);
  assert.equal(payload.proxy_url, 'http://127.0.0.1:7890');
});

test('S3 save and verify use the same suffix and send blank values to clear a draft or saved connection', () => {
  const state = { ...baseState, s3UserAgentSuffix: ' nas-backup_01.prod ' };
  assert.equal(buildS3VerifyPayload(state).user_agent_suffix, 'nas-backup_01.prod');
  for (const isEdit of [false, true]) {
    assert.equal(buildS3Config(state, isEdit).config.user_agent_suffix, 'nas-backup_01.prod');
    assert.equal(buildS3Config(baseState, isEdit).config.user_agent_suffix, '');
  }
  assert.equal(buildS3VerifyPayload(baseState).user_agent_suffix, '');
});

test('s3PresetFor normalizes provider aliases case-insensitively', () => {
  assert.equal(s3PresetFor('aliyun').value, 'Alibaba');
  assert.equal(s3PresetFor('ALIYUN').value, 'Alibaba');
  assert.equal(s3PresetFor('  AliYun_OSS ').value, 'Alibaba');
  assert.equal(s3PresetFor('r2').value, 'Cloudflare');
  assert.equal(s3PresetFor('R2').value, 'Cloudflare');
  assert.equal(s3PresetFor('Cloudflare-R2').value, 'Cloudflare');
});
