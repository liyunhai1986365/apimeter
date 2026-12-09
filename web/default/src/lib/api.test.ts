import axios from 'axios'
import { QueryClient, QueryObserver } from '@tanstack/react-query'
import assert from 'node:assert/strict'
import { test } from 'node:test'
import { toast } from 'sonner'
import { reloadOnViewerStorageChange, useAuthStore } from '@/stores/auth-store'
import { getTaskLogDetail } from '@/features/usage-logs/api'
import { api } from './api'
import { bindViewerQueryCache, viewerQueryKey } from './viewer-query'

test('task details load after the query is unmounted and immediately remounted', async (t) => {
  const originalAdapter = api.defaults.adapter
  const client = new QueryClient()
  const detail = { task_id: 'task_remount', status: 'SUCCESS' }
  api.defaults.adapter = async (config) => ({
    config,
    data: { success: true, data: detail },
    headers: {},
    status: 200,
    statusText: 'OK',
  })
  t.after(() => {
    client.clear()
    api.defaults.adapter = originalAdapter
  })
  const errors = t.mock.method(toast, 'error', () => '')
  const observer = new QueryObserver(client, {
    queryKey: ['task-log-detail', true, detail.task_id],
    queryFn: ({ signal }) => getTaskLogDetail(detail.task_id, true, signal),
    gcTime: 0,
    retry: false,
  })

  const unsubscribe = observer.subscribe(() => {})
  unsubscribe()
  const result = await new Promise<
    ReturnType<typeof observer.getCurrentResult>
  >((resolve) => {
    t.after(
      observer.subscribe((value) => {
        if (!value.isFetching) resolve(value)
      })
    )
  })

  assert.equal(result.status, 'success')
  assert.deepEqual(result.data, detail)
  assert.equal(errors.mock.callCount(), 0)
})

test('ordinary GET requests still share an in-flight response and then refresh', async (t) => {
  const originalAdapter = api.defaults.adapter
  let calls = 0
  api.defaults.adapter = async (config) => ({
    config,
    data: ++calls,
    headers: {},
    status: 200,
    statusText: 'OK',
  })
  t.after(() => {
    api.defaults.adapter = originalAdapter
  })

  const [first, second] = await Promise.all([
    api.get('/api/dedup-regression'),
    api.get('/api/dedup-regression'),
  ])
  assert.equal(first.data, 1)
  assert.equal(second.data, 1)
  const next = await api.get('/api/dedup-regression')
  assert.equal(next.data, 2)
})

test('canceling a GET does not cancel another caller without a signal', async (t) => {
  const originalAdapter = api.defaults.adapter
  api.defaults.adapter = async (config) => ({
    config,
    data: 'loaded',
    headers: {},
    status: 200,
    statusText: 'OK',
  })
  t.after(() => {
    api.defaults.adapter = originalAdapter
  })
  const errors = t.mock.method(toast, 'error', () => '')
  const controller = new AbortController()
  const canceled = api.get('/api/cancel-regression', {
    signal: controller.signal,
  })
  controller.abort()
  const active = api.get('/api/cancel-regression')
  const [canceledResult, activeResult] = await Promise.allSettled([
    canceled,
    active,
  ])

  assert.equal(canceledResult.status, 'rejected')
  assert.ok(axios.isCancel(canceledResult.reason))
  assert.equal(activeResult.status, 'fulfilled')
  assert.equal(activeResult.value.data, 'loaded')
  assert.equal(errors.mock.callCount(), 0)
})

test('expired session, late pricing responses and a new login have isolated caches', async (t) => {
  const client = new QueryClient()
  const unbind = bindViewerQueryCache(client)
  const { auth } = useAuthStore.getState()
  const originalAdapter = api.defaults.adapter
  t.after(() => {
    unbind()
    client.clear()
    api.defaults.adapter = originalAdapter
    auth.reset()
  })
  const notifications = t.mock.method(toast, 'error', () => '')
  const admin = { id: 8, username: 'admin', role: 10, group: 'vip' }
  const member = { id: 9, username: 'member', role: 1, group: 'default' }
  auth.setUser(admin)
  const key = () =>
    viewerQueryKey(['pricing'], useAuthStore.getState().viewerRevision)
  const adminKey = key()
  client.setQueryData(adminKey, ['private'])
  auth.setUser({ ...admin, quota: 9 })
  assert.deepEqual(key(), adminKey)
  assert.deepEqual(client.getQueryData(key()), ['private'])

  let release!: () => void
  const late = new Promise<void>((resolve) => {
    release = resolve
  })
  let started = 0
  api.defaults.adapter = async (config) => {
    const ok = {
      config,
      data: ['public'],
      headers: {},
      status: 200,
      statusText: 'OK',
    }
    if (config.url === '/api/expire' || config.url === '/api/late-401') {
      if (config.url === '/api/late-401') await late
      throw new axios.AxiosError('Unauthorized', undefined, config, undefined, {
        ...ok,
        status: 401,
      })
    }
    if (++started === 1) {
      await late
      return { ...ok, data: ['private'] }
    }
    return ok
  }
  const refresh = () =>
    client.fetchQuery({
      queryKey: key(),
      queryFn: async () => (await api.get('/api/pricing')).data,
    })
  const oldQuery = assert.rejects(refresh())
  const oldSuccess = assert.rejects(api.get('/api/pricing'), axios.isCancel)
  const oldFailure = assert.rejects(api.get('/api/late-401'), axios.isCancel)
  const oldMutation = assert.rejects(api.post('/api/late-401'), axios.isCancel)
  await assert.rejects(api.get('/api/expire'))
  assert.equal(useAuthStore.getState().auth.user, null)
  assert.equal(client.getQueryData(adminKey), undefined)
  assert.equal(client.getQueryData(key()), undefined)

  auth.setUser(member)
  try {
    assert.deepEqual(await refresh(), ['public'])
    assert.equal(started, 2)
  } finally {
    release()
  }
  await Promise.all([oldQuery, oldSuccess, oldFailure, oldMutation])
  assert.deepEqual(useAuthStore.getState().auth.user, member)
  assert.deepEqual(client.getQueryData(key()), ['public'])
  assert.equal(client.getQueryData(adminKey), undefined)
  assert.equal(notifications.mock.callCount(), 1)

  let previous = key()
  auth.setUser({ ...member, group: 'vip' })
  assert.notDeepEqual(key(), previous)
  previous = key()
  auth.setUser({ ...member, group: 'vip', role: 10 })
  assert.notDeepEqual(key(), previous)
})

test('switching between members refreshes manually cached lists, detail and totals', async (t) => {
  const client = new QueryClient()
  const stop = bindViewerQueryCache(client)
  const { auth } = useAuthStore.getState()
  t.after(() => {
    stop()
    client.clear()
    auth.reset()
  })

  const member = { id: 8, username: 'first', role: 1, group: 'default' }
  auth.setUser(member)
  const keys = [
    ['logs', 'common', false, false, 1],
    ['task-log-detail', false, 'sample'],
    ['usage-logs-stats', false, false, {}],
  ]
  for (const key of keys) client.setQueryData(key, 'first account')
  auth.setUser({ ...member, quota: 100 })
  for (const key of keys)
    assert.equal(client.getQueryData(key), 'first account')

  auth.reset()
  auth.setUser({ ...member, id: 9, username: 'second' })
  let requests = 0
  const fetchNext = () => ++requests
  for (const key of keys) {
    assert.equal(client.getQueryData(key), undefined)
    const value = await client.fetchQuery({
      queryKey: key,
      staleTime: Infinity,
      queryFn: fetchNext,
    })
    assert.equal(value, requests)
  }
  assert.equal(requests, keys.length)
  // A workspace account can retain its user ID while its data owner changes.
  auth.setUser({
    ...member,
    id: 9,
    workspace_subaccount: true,
    parent_user_id: 20,
  })
  client.setQueryData(keys[0], 'workspace 20')
  auth.setUser({
    ...member,
    id: 9,
    workspace_subaccount: true,
    parent_user_id: 21,
  })
  assert.equal(client.getQueryData(keys[0]), undefined)
})

test('another tab changing account reloads the view, quota updates keep it', (t) => {
  const { auth } = useAuthStore.getState()
  const user = { id: 9, username: 'member', role: 1, group: 'default' }
  auth.setUser(user)
  const reload = t.mock.fn()
  let stored = JSON.stringify({ ...user, quota: 5 })
  const localStorage = { getItem: () => stored || null }
  const original = Object.getOwnPropertyDescriptor(globalThis, 'window')
  Object.defineProperty(globalThis, 'window', {
    configurable: true,
    value: { localStorage, location: { reload } },
  })
  t.after(() => {
    if (original) Object.defineProperty(globalThis, 'window', original)
    else Reflect.deleteProperty(globalThis, 'window')
    auth.reset()
  })
  const event = {
    key: 'user',
    storageArea: localStorage,
  } as unknown as StorageEvent
  reloadOnViewerStorageChange(event)
  assert.equal(reload.mock.callCount(), 0)
  stored = JSON.stringify({ ...user, id: 10 })
  reloadOnViewerStorageChange(event)
  assert.equal(reload.mock.callCount(), 1)
  stored = ''
  reloadOnViewerStorageChange(event)
  assert.equal(reload.mock.callCount(), 2)
})
