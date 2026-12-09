import type { QueryClient } from '@tanstack/react-query'
import { useAuthStore } from '@/stores/auth-store'

export function viewerQueryKey(
  key: readonly unknown[],
  viewerRevision: number
) {
  return [...key, { viewerRevision }]
}

export function useViewerQueryKey(...key: readonly unknown[]) {
  const revision = useAuthStore((state) => state.viewerRevision)
  return viewerQueryKey(key, revision)
}

export function bindViewerQueryCache(client: QueryClient) {
  return useAuthStore.subscribe((state, previous) => {
    if (state.viewerRevision === previous.viewerRevision) return
    // Unscoped queries include usage logs cached until a manual refresh.
    // Mutation results can also contain account data.
    client.clear()
  })
}
