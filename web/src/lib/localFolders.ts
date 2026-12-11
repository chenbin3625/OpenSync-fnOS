import type { SyncTaskItem } from './api';

/** Normalizes a local path for grouping: trims, collapses slashes, drops trailing slash. */
export function normalizeLocalPath(p: string): string {
  const trimmed = p.trim().replace(/\/+/g, '/');
  if (trimmed.length > 1 && trimmed.endsWith('/')) return trimmed.slice(0, -1);
  return trimmed;
}

/**
 * Groups tasks by local folder. Only folders with more than one target are returned,
 * i.e. one local folder backed up to several clouds.
 */
export function groupTargetsByLocalPath(tasks: SyncTaskItem[]): Map<string, SyncTaskItem[]> {
  const groups = new Map<string, SyncTaskItem[]>();
  for (const task of tasks) {
    const key = normalizeLocalPath(task.local_path);
    const list = groups.get(key);
    if (list) list.push(task);
    else groups.set(key, [task]);
  }
  for (const [key, list] of groups) {
    if (list.length < 2) groups.delete(key);
  }
  return groups;
}
