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
    client.removeQueries({
      predicate: ({ queryKey }) => {
        const scope = queryKey.at(-1)
        return (
          typeof scope === 'object' &&
          scope !== null &&
          'viewerRevision' in scope &&
          scope.viewerRevision === previous.viewerRevision
        )
      },
    })
  })
}
