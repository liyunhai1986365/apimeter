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
import {
  createFileRoute,
  Navigate,
  redirect,
  useLocation,
} from '@tanstack/react-router'
import { useAuthStore } from '@/stores/auth-store'
import { getSelf } from '@/lib/api'
import { getWorkspaceAccountRedirect } from '@/lib/workspace-account'
import { AuthenticatedLayout } from '@/components/layout'

// 内存中的验证标记，避免同一会话中重复验证
let verifiedRevision: number | undefined

function AuthenticatedPage() {
  const viewerRevision = useAuthStore((state) =>
    state.auth.user ? state.viewerRevision : null
  )
  const href = useLocation({ select: (location) => location.href })
  if (viewerRevision === null) {
    return <Navigate to='/sign-in' search={{ redirect: href }} replace />
  }
  return <AuthenticatedLayout key={viewerRevision} />
}

export const Route = createFileRoute('/_authenticated')({
  beforeLoad: async ({ location }) => {
    const { auth, viewerRevision } = useAuthStore.getState()

    // 如果本地没有用户信息，直接跳转登录页
    if (!auth.user) {
      throw redirect({
        to: '/sign-in',
        search: { redirect: location.href },
      })
    }

    let currentUser = auth.user

    // 本地有用户信息，但需要验证 session 是否有效（每个会话只验证一次）
    if (verifiedRevision !== viewerRevision) {
      // 仅 401 视为 session 失效；网络错误/超时/5xx 返回 null 放行，下次导航重验
      const res = await getSelf().catch((err: unknown) =>
        (err as { response?: { status?: number } })?.response?.status === 401
          ? { success: false }
          : null
      )
      if (res?.success && res.data) {
        // 验证成功，更新用户信息（可能有变化）
        auth.setUser(res.data)
        currentUser = res.data
        verifiedRevision = useAuthStore.getState().viewerRevision
      } else if (res) {
        // 验证失败，清除本地缓存并跳转登录页
        auth.reset()
        throw redirect({
          to: '/sign-in',
          search: { redirect: location.href },
        })
      }
    }

    const workspaceAccountRedirect = getWorkspaceAccountRedirect(
      currentUser,
      location.pathname
    )
    if (workspaceAccountRedirect) {
      throw redirect({ to: workspaceAccountRedirect })
    }
  },
  component: AuthenticatedPage,
})
