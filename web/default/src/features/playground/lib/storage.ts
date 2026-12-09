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
import { useAuthStore } from '@/stores/auth-store'
import { STORAGE_KEYS } from '../constants'
import type { PlaygroundConfig, ParameterEnabled, Message } from '../types'
import { sanitizeMessagesOnLoad } from './message-utils'

export function createPlaygroundStorage() {
  const { auth, viewerRevision } = useAuthStore.getState()
  const owner = auth.user
  const prefix =
    owner && owner.id > 0
      ? `playground:default:${owner.id}:${owner.parent_user_id || 0}:`
      : null
  function active() {
    return (
      prefix !== null &&
      viewerRevision === useAuthStore.getState().viewerRevision
    )
  }

  function read<T>(key: string): T | null {
    if (!active()) return null
    try {
      const saved = localStorage.getItem(prefix + key)
      return saved ? JSON.parse(saved) : null
    } catch {
      return null
    }
  }

  function write(key: string, value: unknown) {
    if (!active()) return
    try {
      localStorage.setItem(prefix + key, JSON.stringify(value))
    } catch {
      // Keep the current session usable when browser storage is full.
    }
  }

  return {
    requestUserId(): string | null {
      if (!active() || !owner) return null
      try {
        const stored = JSON.parse(localStorage.getItem('user') || 'null')
        if (
          stored?.id === owner.id &&
          (stored.parent_user_id || 0) === (owner.parent_user_id || 0)
        )
          return String(owner.id)
      } catch {
        // A login can be removed or replaced in another tab before its storage event.
      }
      return null
    },
    loadConfig: () =>
      read<Partial<PlaygroundConfig>>(STORAGE_KEYS.CONFIG) ?? {},
    saveConfig: (value: PlaygroundConfig) => write(STORAGE_KEYS.CONFIG, value),
    loadParameterEnabled: () =>
      read<Partial<ParameterEnabled>>(STORAGE_KEYS.PARAMETER_ENABLED) ?? {},
    saveParameterEnabled: (value: ParameterEnabled) =>
      write(STORAGE_KEYS.PARAMETER_ENABLED, value),
    loadMessages() {
      const saved = read<Message[]>(STORAGE_KEYS.MESSAGES)
      if (!Array.isArray(saved)) return []
      return sanitizeMessagesOnLoad(saved)
    },
    saveMessages: (value: Message[]) => write(STORAGE_KEYS.MESSAGES, value),
  }
}
