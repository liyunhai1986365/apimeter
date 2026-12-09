/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { create } from 'zustand'
import { syncCustomerServiceUser } from '@/lib/customer-service-script'
import type { AffiliateRewardPolicy } from '@/features/invite/types'

export type UserPermissions = {
  sidebar_settings?: boolean
  sidebar_modules?: Record<string, unknown>
  agent_console?: boolean
}

export interface AuthUser {
  id: number
  username: string
  display_name?: string
  email?: string
  role: number
  status?: number
  group?: string
  quota?: number
  credit_quota?: number
  used_quota?: number
  request_count?: number
  aff_code?: string
  aff_count?: number
  aff_quota?: number
  aff_history_quota?: number
  inviter_id?: number
  affiliate_role?: string
  affiliate_policy?: AffiliateRewardPolicy
  github_id?: string
  oidc_id?: string
  wechat_id?: string
  telegram_id?: string
  linux_do_id?: string
  setting?: Record<string, unknown> | string
  stripe_customer?: string
  has_agent?: boolean
  sidebar_modules?: string
  permissions?: UserPermissions
  workspace_subaccount?: boolean
  parent_user_id?: number
  must_change_password?: boolean
  allowed_modules?: string[]
}

interface AuthState {
  viewerRevision: number
  auth: {
    user: AuthUser | null
    setUser: (user: AuthUser | null) => void
    reset: () => void
  }
}

function readStoredUser(): AuthUser | null {
  if (typeof window === 'undefined') return null
  try {
    const saved = window.localStorage.getItem('user')
    return saved ? JSON.parse(saved) : null
  } catch {
    window.localStorage.removeItem('user')
    return null
  }
}

function viewerChanged(previous: AuthUser | null, next: AuthUser | null) {
  return (
    previous?.id !== next?.id ||
    previous?.role !== next?.role ||
    previous?.group !== next?.group ||
    (previous?.parent_user_id ?? 0) !== (next?.parent_user_id ?? 0) ||
    Boolean(previous?.workspace_subaccount) !==
      Boolean(next?.workspace_subaccount) ||
    Boolean(previous?.has_agent) !== Boolean(next?.has_agent) ||
    Boolean(previous?.must_change_password) !==
      Boolean(next?.must_change_password)
  )
}

// Cookies and the persisted login are shared across tabs, while query caches are local.
export function reloadOnViewerStorageChange(event: StorageEvent) {
  if (
    event.storageArea !== window.localStorage ||
    (event.key !== 'user' && event.key !== null)
  )
    return
  if (viewerChanged(useAuthStore.getState().auth.user, readStoredUser()))
    window.location.reload()
}

export const useAuthStore = create<AuthState>()((set) => {
  return {
    viewerRevision: 0,
    auth: {
      user: readStoredUser(),
      setUser: (user) => {
        // Persist user to localStorage
        if (typeof window !== 'undefined') {
          if (user) {
            window.localStorage.setItem('user', JSON.stringify(user))
          } else {
            window.localStorage.removeItem('user')
          }
        }
        syncCustomerServiceUser(user)
        set((state) => {
          const previous = state.auth.user
          const changed = viewerChanged(previous, user)
          return {
            viewerRevision: state.viewerRevision + Number(changed),
            auth: { ...state.auth, user },
          }
        })
      },
      reset: () => {
        if (typeof window !== 'undefined') {
          window.localStorage.removeItem('user')
        }
        syncCustomerServiceUser(null)
        set((state) => ({
          viewerRevision:
            state.viewerRevision + Number(state.auth.user !== null),
          auth: { ...state.auth, user: null },
        }))
      },
    },
  }
})
