const storageKey = 'opensync.task-policy-templates';

export interface TaskPolicyTemplate {
  name: string;
  policy: {
    mode: string;
    deletePolicy: string;
    conflictPolicy: string;
    mirrorDeletePolicy: string;
    watchEnabled: boolean;
    normalizeNFC: boolean;
    excludedTypes: string[];
    excludedCategories: string[];
    customExts: string[];
    advancedPatternsText: string;
    minBytes: number;
    maxBytes: number;
  };
}

export function readTaskTemplates(): TaskPolicyTemplate[] {
  try {
    const value: unknown = JSON.parse(window.localStorage.getItem(storageKey) ?? '[]');
    return Array.isArray(value) ? value : [];
  } catch {
    return [];
  }
}

export function saveTaskTemplates(templates: TaskPolicyTemplate[]) {
  window.localStorage.setItem(storageKey, JSON.stringify(templates));
}
