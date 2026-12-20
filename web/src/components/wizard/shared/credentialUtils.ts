export interface IsMaskedSecretOptions {
  treatEmptyAsMasked?: boolean;
}

/**
 * Checks whether a credential string is a redacted placeholder returned by the API.
 */
export function isMaskedSecret(
  value: string | undefined,
  options: IsMaskedSecretOptions = {},
): boolean {
  const trimmed = (value ?? '').trim();
  if (!trimmed) {
    return Boolean(options.treatEmptyAsMasked);
  }
  return /^\*+$/u.test(trimmed) || trimmed.toUpperCase() === '[REDACTED]';
}

export interface ParsedJsonObject {
  json: string;
  data: Record<string, unknown>;
}

/**
 * Extracts and parses a single JSON object from raw pasted text (e.g. CLI output).
 * Returns both the normalized JSON string and the parsed object to avoid double JSON.parse calls.
 */
export function parseJsonObject(raw: string): ParsedJsonObject | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const start = trimmed.indexOf('{');
  const end = trimmed.lastIndexOf('}');
  if (start < 0 || end <= start) return null;
  try {
    const parsed: unknown = JSON.parse(trimmed.slice(start, end + 1));
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
    return {
      json: JSON.stringify(parsed),
      data: parsed as Record<string, unknown>,
    };
  } catch {
    return null;
  }
}

export function extractJsonObject(raw: string): string | null {
  return parseJsonObject(raw)?.json ?? null;
}

/**
 * Extracts an OAuth token JSON object containing a non-empty access_token or refresh_token.
 * Returns both the serialized JSON and the parsed object.
 */
export function extractTokenJson(raw: string): ParsedJsonObject | null {
  const parsed = parseJsonObject(raw);
  if (!parsed) return null;
  const hasAccess =
    typeof parsed.data.access_token === 'string' && parsed.data.access_token.trim().length > 0;
  const hasRefresh =
    typeof parsed.data.refresh_token === 'string' && parsed.data.refresh_token.trim().length > 0;
  if (!hasAccess && !hasRefresh) return null;
  return parsed;
}

/**
 * Extracts the `code` query parameter from a pasted OAuth callback URL.
 * Returns null if the input is not a URL containing a `code` parameter.
 */
export function extractOAuthCode(input: string): string | null {
  const trimmed = input.trim();
  if (!trimmed) return null;
  try {
    const parsed = new URL(trimmed);
    const code = parsed.searchParams.get('code');
    if (code) return code;
  } catch {
    // Raw authorization code pasted directly
  }
  return null;
}
