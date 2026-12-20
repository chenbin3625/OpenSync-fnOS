import { useQuery } from '@tanstack/react-query';
import { api, type RemoteItem } from './api';
import { personalVaultFilterScope } from './cloudsync';

export function usePersonalVaultFilter(remote: RemoteItem | null | undefined, remotePath: string) {
  const scope = personalVaultFilterScope(remote, remotePath);
  const needsDiscovery = scope === 'discover';
  const remoteId = remote?.id;

  // Imported rclone tokens can have no drive_type until the backend first opens
  // the drive. Reuse its normal discovery, including proxy and token refresh.
  const discovery = useQuery({
    queryKey: ['vault-drive-type', remoteId],
    enabled: needsDiscovery,
    staleTime: Infinity,
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => {
      if (!remoteId) return '';
      const result = await api.testRemote(remoteId, signal);
      if (!result.ok) throw new Error(result.message || '连接测试失败');
      const remotes = await api.listRemotes(signal);
      return remotes.find((item) => item.id === remoteId)?.config?.drive_type ?? '';
    },
  });

  return {
    available: scope === 'available' || (needsDiscovery && discovery.data === 'personal'),
    loading: needsDiscovery && discovery.isLoading,
    unknown: needsDiscovery && discovery.isFetched && !discovery.data,
  };
}
