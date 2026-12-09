export interface TrimAclContext {
  /** Task or authorized local directory path (e.g. /vol1/1000/Photos) */
  localPath?: string | null;
  /** Relative file/folder path within localPath (e.g. 2026/a.jpg) */
  relPath?: string | null;
}

export interface TrimAclDiagnosis {
  isPermissionError: boolean;
  /** Concrete offending file or subdirectory path if detected */
  offendingPath: string | null;
  /** Authorized root / task directory path if available */
  rootPath: string | null;
  /** Direct trimacl repair command when a concrete path is identified */
  fixCommand: string | null;
  /** Recursive getfattr inspection command for locating broken TrimACL entries */
  inspectCommand: string;
  /** Recommended primary command to show & copy */
  primaryCommand: string;
  /** Label describing the primary command */
  primaryCommandKind: 'fix' | 'inspect';
}

const PERMISSION_ERROR_PATTERNS: RegExp[] = [
  /permission\s+denied/i,
  /\beacces\b/i,
  /\beperm\b/i,
  /operation\s+not\s+permitted/i,
  /trim[_\s-]?acl/i,
  /exclude\s+inheritance/i,
  /权限不足/,
  /无(?:读|写|读写|访问)?权限/,
  /拒绝访问/,
];

const SYSCALL_PATH_ERROR_RE =
  /\b(?:openat|open|stat|lstat|readdir|readfile|mkdir|mkdirat|remove|unlinkat|chmod|chown|linkat|readlinkat|create)\s+(?:"([^"\r\n]+)"|'([^'\r\n]+)'|([^\r\n:]+?)):\s*(?:permission\s+denied|eacces|operation\s+not\s+permitted|eperm|权限不足)/i;

const RENAME_PATH_ERROR_RE =
  /\b(?:renameat|rename)\s+("[^"\r\n]+"|'[^'\r\n]+'|\/\S+)\s+(?:"[^"\r\n]+"|'[^'\r\n]+'|\/\S+):\s*(?:permission\s+denied|eacces|operation\s+not\s+permitted|eperm|权限不足)/i;

const QUOTED_PATH_RE = /["'`「]((?:\/|(?:\.\.?\/)?[^\s"'`」]+\/)[^"'`」\r\n]+)["'`」]/;

const BARE_UNIX_PATH_RE = /(\/(?:vol\d+|mnt|data|share|home|tmp|var)\/[^\s:："'`<>|,;，；]+)/;

const SKIPPED_LOCAL_PATH_RE = /无访问权限的本地路径（([^）\r\n]+?)）/;

function cleanPath(raw?: string | null): string {
  if (!raw) return '';
  let value = raw.trim().replace(/^["'`「]+|["'`」]+$/g, '').trim();
  if (value.length > 1) {
    value = value.replace(/\/+$/, '');
  }
  return value;
}

function joinPosixPath(base: string, rel: string): string {
  const cleanBase = cleanPath(base);
  const cleanRel = rel
    .trim()
    .replace(/\\/g, '/')
    .replace(/^\.\/+/, '')
    .replace(/^\/+|\/+$/g, '');
  if (!cleanBase) return cleanRel;
  if (!cleanRel || cleanRel === '.') return cleanBase;
  return `${cleanBase}/${cleanRel}`;
}

export function escapeBashDoubleQuoted(value: string): string {
  return value.replace(/([\\"`$])/g, '\\$1');
}

export function isTrimAclPermissionError(message?: string | null): boolean {
  const text = (message ?? '').trim();
  if (!text) return false;
  return PERMISSION_ERROR_PATTERNS.some((re) => re.test(text));
}

export function extractOffendingPath(
  message?: string | null,
  context?: TrimAclContext,
): string | null {
  const text = (message ?? '').trim();
  const rootPath = cleanPath(context?.localPath);
  const relPath = (context?.relPath ?? '').trim();

  let extracted = '';

  const syscallMatch = text.match(SYSCALL_PATH_ERROR_RE);
  if (syscallMatch) {
    extracted = cleanPath(syscallMatch[1] || syscallMatch[2] || syscallMatch[3]);
  }

  if (!extracted) {
    const renameMatch = text.match(RENAME_PATH_ERROR_RE);
    if (renameMatch) {
      extracted = cleanPath(renameMatch[1]);
    }
  }

  if (!extracted) {
    const quotedMatch = text.match(QUOTED_PATH_RE);
    if (quotedMatch) {
      extracted = cleanPath(quotedMatch[1]);
    }
  }

  if (!extracted) {
    const bareMatch = text.match(BARE_UNIX_PATH_RE);
    if (bareMatch) {
      extracted = cleanPath(bareMatch[1]);
    }
  }

  if (!extracted) {
    const skippedMatch = text.match(SKIPPED_LOCAL_PATH_RE);
    if (skippedMatch) {
      const firstPath = skippedMatch[1].split('、')[0].replace(/\s*等$/, '').trim();
      extracted = cleanPath(firstPath);
    }
  }

  if (extracted && extracted !== '.') {
    if (extracted.startsWith('/')) {
      return extracted;
    }
    if (rootPath) {
      return joinPosixPath(rootPath, extracted);
    }
    return extracted;
  }

  if (rootPath && relPath) {
    return joinPosixPath(rootPath, relPath);
  }

  return null;
}

export function diagnoseTrimAclError(
  message?: string | null,
  context?: TrimAclContext,
): TrimAclDiagnosis {
  const isPermissionError = isTrimAclPermissionError(message);
  const rootPath = cleanPath(context?.localPath) || null;
  if (!isPermissionError) {
    const fallbackTarget = rootPath || '<授权目录路径>';
    const inspectCommand = `sudo getfattr -R -n system.trim_acl "${escapeBashDoubleQuoted(fallbackTarget)}"`;
    return {
      isPermissionError: false,
      offendingPath: null,
      rootPath,
      fixCommand: null,
      inspectCommand,
      primaryCommand: inspectCommand,
      primaryCommandKind: 'inspect',
    };
  }

  const offendingPath = extractOffendingPath(message, context);
  const fixCommand = offendingPath
    ? `sudo /usr/trim/bin/trimacl -b "${escapeBashDoubleQuoted(offendingPath)}"`
    : null;
  const inspectTarget = rootPath || offendingPath || '<授权目录路径>';
  const inspectCommand = `sudo getfattr -R -n system.trim_acl "${escapeBashDoubleQuoted(inspectTarget)}"`;

  return {
    isPermissionError: true,
    offendingPath,
    rootPath,
    fixCommand,
    inspectCommand,
    primaryCommand: fixCommand ?? inspectCommand,
    primaryCommandKind: fixCommand ? 'fix' : 'inspect',
  };
}
