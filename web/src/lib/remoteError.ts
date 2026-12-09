export type RemoteErrorCategory =
  | 'auth'
  | 'network'
  | 'path'
  | 'permission'
  | 'quota'
  | 'unknown';

export interface RemoteErrorDescription {
  category: RemoteErrorCategory;
  summary: string;
  hint: string;
  actionLabel: string;
}

const EDIT_ACTION = '编辑连接与凭据';

function includesAny(value: string, keywords: string[]): boolean {
  return keywords.some((keyword) => value.includes(keyword));
}

export function describeRemoteError(
  message?: string,
  status?: string,
): RemoteErrorDescription {
  const normalized = `${status ?? ''} ${message ?? ''}`.toLowerCase();

  if (includesAny(normalized, ['permission denied', 'eacces', 'eperm'])) {
    return {
      category: 'permission',
      summary: '云端目录访问权限不足',
      hint: '请确认账号拥有目标目录的读写权限，并检查 WebDAV、SMB 或服务端目录授权。',
      actionLabel: EDIT_ACTION,
    };
  }

  if (
    includesAny(normalized, [
      '401',
      'invalid_grant',
      'unauthorized',
      'token',
      'cookie',
      'auth',
    ])
  ) {
    return {
      category: 'auth',
      summary: '云端认证已失效',
      hint: '请更新账号、访问令牌或 Cookie，保存后重新测试连接。',
      actionLabel: EDIT_ACTION,
    };
  }

  if (includesAny(normalized, ['quota', 'insufficient', '429', 'too many requests'])) {
    return {
      category: 'quota',
      summary: '云端配额不足或请求已受限',
      hint: '请清理云端空间、降低 API 请求频率，或等待限额恢复后再重试。',
      actionLabel: EDIT_ACTION,
    };
  }

  if (
    includesAny(normalized, [
      'timeout',
      'deadline',
      'connection refused',
      'no such host',
      'dns',
      'network',
      'unreachable',
      'proxy',
    ])
  ) {
    const timedOut = includesAny(normalized, ['timeout', 'deadline']);
    return {
      category: 'network',
      summary: timedOut ? '网络连接超时' : '无法连接到云端服务',
      hint: '请检查本机网络、代理设置与云端服务可达性，必要时调整代理后重试。',
      actionLabel: EDIT_ACTION,
    };
  }

  if (
    includesAny(normalized, [
      'not found',
      'no such file',
      'path',
      'propfind',
      'unsupported protocol scheme',
    ])
  ) {
    const invalidWebDav = includesAny(normalized, ['propfind', 'unsupported protocol scheme']);
    return {
      category: 'path',
      summary: invalidWebDav ? 'WebDAV 地址或协议无效' : '云端路径不存在或无法访问',
      hint: '请检查服务器地址、协议前缀和远端根目录是否填写正确。',
      actionLabel: EDIT_ACTION,
    };
  }

  return {
    category: 'unknown',
    summary: '连接出现异常',
    hint: '请查看技术详情并核对连接配置，修改后重新测试连接。',
    actionLabel: EDIT_ACTION,
  };
}
