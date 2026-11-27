import type { ReactNode } from 'react';
import { Toast } from '@douyinfe/semi-ui';

// Configure global Toast presentation once for consistent UX across all pages.
Toast.config({
  top: 16,
  duration: 3,
  theme: 'light',
});

export interface NotifyOptions {
  id?: string;
  duration?: number;
}

export const notify = {
  success(content: ReactNode, opts?: NotifyOptions) {
    return Toast.success({
      content,
      showClose: true,
      duration: opts?.duration ?? 3,
      ...(opts?.id ? { id: opts.id } : {}),
    });
  },
  info(content: ReactNode, opts?: NotifyOptions) {
    return Toast.info({
      content,
      showClose: true,
      duration: opts?.duration ?? 3,
      ...(opts?.id ? { id: opts.id } : {}),
    });
  },
  warning(content: ReactNode, opts?: NotifyOptions) {
    return Toast.warning({
      content,
      showClose: true,
      duration: opts?.duration ?? 4,
      ...(opts?.id ? { id: opts.id } : {}),
    });
  },
  error(content: ReactNode, opts?: NotifyOptions) {
    return Toast.error({
      content,
      showClose: true,
      duration: opts?.duration ?? 5,
      ...(opts?.id ? { id: opts.id } : {}),
    });
  },
  close(id: string) {
    Toast.close(id);
  },
};
