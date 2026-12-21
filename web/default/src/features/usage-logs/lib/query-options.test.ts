import assert from 'node:assert/strict'
import { describe, test } from 'node:test'
import {
  logStatRefetchType,
  usageLogsManualRefreshQueryOptions,
} from './query-options'

describe('usageLogsManualRefreshQueryOptions', () => {
  test('disables background refetching for log pages', () => {
    assert.deepEqual(usageLogsManualRefreshQueryOptions, {
      refetchInterval: false,
      refetchOnMount: false,
      refetchOnReconnect: false,
      refetchOnWindowFocus: false,
      staleTime: Number.POSITIVE_INFINITY,
    })
  })
})

test('changing an ID or resetting filters must not refetch the previous stats', () => {
  const period = { startTime: 1789833600000, endTime: 1797774960000 }
  const current = { ...period, requestId: 'A', page: 2, pageSize: 100 }
  assert.equal(
    logStatRefetchType(current, { ...period, requestId: 'B' }),
    'none'
  )
  assert.equal(
    logStatRefetchType(current, { ...period, upstreamRequestId: 'A' }),
    'none'
  )
  assert.equal(logStatRefetchType(current, period), 'none')
  assert.equal(
    logStatRefetchType(current, { requestId: 'A', ...period, page: 1 }),
    'active'
  )
})
