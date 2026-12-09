import assert from 'node:assert/strict'
import { test } from 'node:test'
import { useAuthStore } from '@/stores/auth-store'
import {
  DEFAULT_CONFIG,
  DEFAULT_PARAMETER_ENABLED,
  STORAGE_KEYS,
} from '../constants'
import { createUserMessage } from './message-utils'
import { createPlaygroundStorage } from './storage'

test('playground preserves owned messages and rejects stale sessions across account or workspace changes', (t) => {
  const values = new Map<string, string>()
  const storage = {
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => values.set(key, value),
    removeItem: (key: string) => values.delete(key),
  }
  const { auth } = useAuthStore.getState()
  for (const [key, value] of Object.entries({
    window: { localStorage: storage },
    localStorage: storage,
  })) {
    const original = Object.getOwnPropertyDescriptor(globalThis, key)
    Object.defineProperty(globalThis, key, { configurable: true, value })
    t.after(() => {
      if (original) Object.defineProperty(globalThis, key, original)
      else Reflect.deleteProperty(globalThis, key)
    })
  }
  t.after(() => auth.reset())
  const messages = [createUserMessage('private A')]
  storage.setItem(STORAGE_KEYS.MESSAGES, JSON.stringify(messages))
  const anonymous = createPlaygroundStorage()
  anonymous.saveMessages(messages)
  assert.equal(anonymous.requestUserId(), null)
  const first = { id: 8, role: 1, username: 'first', parent_user_id: 30 }
  const second = { ...first, id: 9 }
  auth.setUser(first)
  const a = createPlaygroundStorage()
  assert.deepEqual(a.loadMessages(), [])
  assert.equal(a.requestUserId(), '8')
  a.saveMessages(messages)
  a.saveConfig({ ...DEFAULT_CONFIG, model: 'first-model' })
  a.saveParameterEnabled({ ...DEFAULT_PARAMETER_ENABLED, temperature: true })
  storage.setItem('user', JSON.stringify(second))
  assert.equal(a.requestUserId(), null)
  auth.setUser(second)
  const b = createPlaygroundStorage()
  assert.deepEqual(b.loadMessages(), [])
  assert.deepEqual(b.loadConfig(), {})
  assert.deepEqual(b.loadParameterEnabled(), {})
  b.saveMessages([createUserMessage('private B')])
  auth.setUser({ ...first, parent_user_id: 31 })
  assert.deepEqual(createPlaygroundStorage().loadMessages(), [])
  auth.setUser(first)
  a.saveMessages([])
  assert.equal(a.requestUserId(), null)
  const restored = createPlaygroundStorage()
  assert.deepEqual(restored.loadMessages(), messages)
  assert.equal(restored.loadConfig().model, 'first-model')
  assert.equal(restored.loadParameterEnabled().temperature, true)
  auth.reset()
  assert.deepEqual(restored.loadMessages(), [])
})
