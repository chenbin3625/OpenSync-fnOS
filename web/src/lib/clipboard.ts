import { notify } from './notify';

/**
 * Clipboard copy helper that works reliably over plain HTTP LAN URLs
 * (e.g. http://10.10.11.250:5666) where navigator.clipboard is unavailable.
 */
export async function copyText(text: string): Promise<boolean> {
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // Fall through to legacy textarea copy
    }
  }
  try {
    const textarea = document.createElement('textarea');
    textarea.value = text;
    textarea.setAttribute('readonly', '');
    textarea.style.position = 'fixed';
    textarea.style.top = '-9999px';
    textarea.style.left = '-9999px';
    document.body.appendChild(textarea);
    textarea.focus();
    textarea.select();
    const ok = document.execCommand('copy');
    document.body.removeChild(textarea);
    return ok;
  } catch {
    return false;
  }
}

export async function copyTextWithToast(
  text: string,
  successMessage = '已复制到剪贴板',
  errorMessage = '复制失败，请手动复制',
): Promise<boolean> {
  const ok = await copyText(text);
  if (ok) {
    notify.success(successMessage);
  } else {
    notify.error(errorMessage);
  }
  return ok;
}
