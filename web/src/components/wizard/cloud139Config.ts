export interface Cloud139AuthState {
  c139Tab: 'qr' | 'token';
  c139Authorization: string;
  c139HasAuthorization: boolean;
  c139TokenExpiresAt: string;
  c139RootFolderId: string;
  c139ClientType: 'pc' | 'web';
  c139RemoveWay: 'trash' | 'delete';
  c139UploadConcurrency: number;
}

export function buildCloud139Config(
  state: Cloud139AuthState,
  mode: 'create' | 'edit',
  existingRootId?: string,
): { config: Record<string, string> } | { error: string } {
  const authorization = state.c139Authorization.trim();
  if (mode === 'create' && !authorization) {
    return { error: '请先扫码登录或填写移动云盘 Authorization 令牌' };
  }
  const config: Record<string, string> = {
    client_type: state.c139ClientType,
    remove_way: state.c139RemoveWay,
    upload_concurrency: String(Math.min(6, Math.max(1, Math.round(state.c139UploadConcurrency || 2)))),
  };
  if (authorization) config.authorization = authorization;
  if (state.c139TokenExpiresAt.trim()) config.token_expires_at = state.c139TokenExpiresAt.trim();

  const rootId = state.c139RootFolderId.trim();
  if (rootId || (mode === 'edit' && existingRootId)) {
    config.root_folder_id = rootId || '/';
  }
  return { config };
}
