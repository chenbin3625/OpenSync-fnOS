export interface Cloud189AuthState {
  c189Type: 'personal' | 'family';
  c189Username: string;
  c189Password: string;
  c189SmsCode: string;
  c189AccessToken: string;
  c189RefreshToken: string;
  c189SessionKey: string;
  c189SessionSecret: string;
  c189DeviceId: string;
  c189UserFinger: string;
  c189FamilyId: string;
  c189RootFolderId: string;
  c189RapidUpload: boolean;
  c189UploadConcurrency: number;
}

export function buildCloud189Config(
  state: Cloud189AuthState,
  mode: 'create' | 'edit',
  existingRootId?: string,
): { config: Record<string, string> } | { error: string } {
  const hasCreds =
    Boolean(state.c189Username.trim() && state.c189Password) ||
    Boolean(state.c189RefreshToken.trim()) ||
    Boolean(state.c189AccessToken.trim()) ||
    Boolean(state.c189SessionKey.trim() && state.c189SessionSecret.trim());
  if (mode === 'create' && !hasCreds) {
    return { error: '请填写天翼云盘账号与密码，或先填写 Refresh Token' };
  }

  const config: Record<string, string> = {
    type: state.c189Type,
    rapid_upload: state.c189RapidUpload ? 'true' : 'false',
    upload_concurrency: String(
      Math.min(8, Math.max(1, Math.round(state.c189UploadConcurrency || 3))),
    ),
  };
  if (state.c189Username.trim()) config.username = state.c189Username.trim();
  if (state.c189Password) config.password = state.c189Password;
  if (state.c189SmsCode.trim()) config.sms_code = state.c189SmsCode.trim();
  if (state.c189AccessToken.trim()) config.access_token = state.c189AccessToken.trim();
  if (state.c189RefreshToken.trim()) config.refresh_token = state.c189RefreshToken.trim();
  if (state.c189SessionKey.trim()) config.session_key = state.c189SessionKey.trim();
  if (state.c189SessionSecret.trim()) config.session_secret = state.c189SessionSecret.trim();
  if (state.c189DeviceId.trim()) config.device_id = state.c189DeviceId.trim();
  if (state.c189UserFinger.trim()) config.user_finger = state.c189UserFinger.trim();
  if (state.c189FamilyId.trim()) config.family_id = state.c189FamilyId.trim();

  const rootID = state.c189RootFolderId.trim();
  if (rootID) {
    config.root_folder_id = rootID;
  } else if (mode === 'edit' && existingRootId) {
    // Clearing a custom root must submit the space default explicitly;
    // otherwise the update merge keeps the previous root_folder_id.
    config.root_folder_id = state.c189Type === 'family' ? '' : '-11';
  }
  return { config };
}
