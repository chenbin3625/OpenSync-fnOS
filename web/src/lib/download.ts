/**
 * Parses a filename from a Content-Disposition header (supports RFC 5987 filename*).
 */
export function parseContentDispositionFilename(contentDisposition: string, fallback: string): string {
  const extMatch = /filename\*\s*=\s*(?:UTF-8'')?("?)([^";\r\n]+)\1/i.exec(contentDisposition);
  if (extMatch?.[2]) {
    const raw = extMatch[2].trim();
    try {
      return decodeURIComponent(raw);
    } catch {
      return raw;
    }
  }
  const match = /filename\s*=\s*"?([^";\r\n]+)"?/i.exec(contentDisposition);
  if (match?.[1]) {
    const raw = match[1].trim();
    try {
      return decodeURIComponent(raw);
    } catch {
      return raw;
    }
  }
  return fallback;
}

/**
 * Triggers a browser download for a Blob and revokes the temporary object URL.
 */
export function downloadBlob(blob: Blob, filename: string): void {
  const objectUrl = window.URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = objectUrl;
  anchor.download = filename;
  anchor.style.display = 'none';
  document.body.appendChild(anchor);
  anchor.click();
  document.body.removeChild(anchor);
  window.setTimeout(() => window.URL.revokeObjectURL(objectUrl), 1000);
}

/**
 * Triggers a browser download for plain-text content.
 */
export function downloadText(
  content: string,
  filename: string,
  mimeType = 'text/plain;charset=utf-8',
): void {
  downloadBlob(new Blob([content], { type: mimeType }), filename);
}

/**
 * Triggers a browser download from a direct URL.
 */
export function triggerUrlDownload(url: string, filename?: string): void {
  const anchor = document.createElement('a');
  anchor.href = url;
  if (filename) {
    anchor.download = filename;
  }
  anchor.rel = 'noopener noreferrer';
  anchor.style.display = 'none';
  document.body.appendChild(anchor);
  anchor.click();
  document.body.removeChild(anchor);
}

/**
 * Escapes a CSV cell with RFC 4180 quoting and spreadsheet formula neutralization.
 */
export function escapeCsvCell(value: unknown): string {
  let str = String(value ?? '');
  if (/^[=+\-@\t\r]/.test(str)) {
    str = `'${str}`;
  }
  if (/[",\r\n]/.test(str)) {
    return `"${str.replace(/"/g, '""')}"`;
  }
  return str;
}

/**
 * Exports rows as a UTF-8 BOM CSV file.
 */
export function exportCsv(headers: readonly string[], rows: readonly (readonly unknown[])[], filename: string): void {
  const lines = [headers, ...rows].map((row) => row.map(escapeCsvCell).join(',')).join('\r\n');
  downloadBlob(new Blob([`\uFEFF${lines}`], { type: 'text/csv;charset=utf-8;' }), filename);
}
