import { QueryClient } from '@tanstack/react-query'
import { useAuthStore } from '@/store/authStore'

/**
 * The one QueryClient of the SPA. It lives for the whole browser session,
 * across logins and page navigations.
 */
export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 30_000,
      retry: 1,
    },
  },
})

// A response fetched for one user must not be served to the next one: the
// cache is shared, so an admin-only payload — the instance-wide proxy, for
// example — would outlive the session that fetched it. Dropping the cache on
// every change of identity is the cheapest way to keep that from happening.
let currentUserId = useAuthStore.getState().user?.id ?? null
useAuthStore.subscribe(state => {
  const nextUserId = state.user?.id ?? null
  if (nextUserId === currentUserId) return
  // The first identity of a session is not a change of user: the store keeps
  // only the token, so init() rehydrates the user on every page load. Clearing
  // there would drop the cache — and refetch every query — on every load.
  const isAnotherUser = currentUserId !== null
  currentUserId = nextUserId
  if (isAnotherUser) queryClient.clear()
})
