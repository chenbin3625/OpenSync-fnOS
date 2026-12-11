export interface Pan115AuthState {
  p115Tab: 'qr' | 'token' | 'cookie';
  p115Cookie: string;
  p115HasCookie: boolean;
  p115ClientId: string;
  p115ClientSecret: string;
  p115AccessToken: string;
  p115HasAccessToken: boolean;
  p115RefreshToken: string;
  p115HasRefreshToken: boolean;
  p115TokenExpiresAt: string;
  p115RootFolderId: string;
  p115UploadConcurrency: number;
}

export function buildPan115Config(
  state: Pan115AuthState,
  mode: 'create' | 'edit',
  existingConfig: Record<string, string> = {},
): { config: Record<string, string> } | { error: string } {
  const isEdit = mode === 'edit';
  const isCookie = state.p115Tab === 'cookie';
  const wasCookie = existingConfig.login_mode === 'cookie';
  const config: Record<string, string> = { login_mode: isCookie ? 'cookie' : 'open' };
  if (isCookie) {
    const cookie = state.p115Cookie.trim();
    if (!cookie && !(isEdit && wasCookie && state.p115HasCookie)) {
      return { error: '请填写本人 115 账号的 Cookie' };
    }
    if (cookie) config.cookie = cookie;
  } else {
    const access = state.p115AccessToken.trim();
    const refresh = state.p115RefreshToken.trim();
    const hasSavedToken = isEdit && !wasCookie && (state.p115HasAccessToken || state.p115HasRefreshToken);
    if (!access && !refresh && !hasSavedToken) {
      return { error: '请先使用 115 App 扫码授权，或手动填写 Refresh Token / Access Token' };
    }
    if (state.p115ClientId.trim()) config.client_id = state.p115ClientId.trim();
    if (state.p115ClientSecret.trim()) config.client_secret = state.p115ClientSecret.trim();
    if (access) config.access_token = access;
    if (refresh) config.refresh_token = refresh;
    if ((access || refresh) && state.p115TokenExpiresAt.trim()) config.token_expires_at = state.p115TokenExpiresAt.trim();
  }

  const rootId = state.p115RootFolderId.trim();
  if (rootId || (isEdit && existingConfig.root_folder_id)) {
    config.root_folder_id = rootId || '0';
  }
  const uploadConcurrency = String(Math.min(6, Math.max(1, Math.round(state.p115UploadConcurrency || 2))));
  if (!isEdit || uploadConcurrency !== String(Math.min(6, Math.max(1, Number(existingConfig.upload_concurrency) || 2)))) {
    config.upload_concurrency = uploadConcurrency;
  }
  return { config };
}
