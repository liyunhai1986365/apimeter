import { createElement } from 'react'
import assert from 'node:assert/strict'
import { test } from 'node:test'
import { renderToStaticMarkup } from 'react-dom/server'
import { api } from '@/lib/api'
import { DEFAULT_CONFIG, DEFAULT_PARAMETER_ENABLED } from '../constants'
import { createLoadingAssistantMessage, createUserMessage } from '../lib'
import { useChatHandler } from './use-chat-handler'

test('chat submission changes history and starts the request only for the active owner', async (t) => {
  let activeOwner: string | null = null
  const original = [createUserMessage('previous message')]
  const proposed = [
    createUserMessage('new draft'),
    createLoadingAssistantMessage(),
  ]
  let history = original
  const ready = t.mock.fn(
    (submit: ReturnType<typeof useChatHandler>['sendChat']) => submit
  )
  function Chat() {
    const { sendChat } = useChatHandler({
      requestUserId: () => activeOwner,
      config: { ...DEFAULT_CONFIG, stream: false },
      parameterEnabled: DEFAULT_PARAMETER_ENABLED,
      onMessageUpdate: (value) => {
        history = typeof value === 'function' ? value(history) : value
      },
    })
    ready(sendChat)
    return null
  }
  renderToStaticMarkup(createElement(Chat))
  const [submit] = ready.mock.calls[0].arguments

  let calls = 0
  const adapter = api.defaults.adapter
  t.after(() => {
    api.defaults.adapter = adapter
  })
  api.defaults.adapter = async (config) => {
    calls++
    assert.equal(config.headers.get('New-Api-User'), '11')
    return {
      config,
      data: { choices: [{ message: { content: 'answer' } }] },
      headers: {},
      status: 200,
      statusText: 'OK',
    }
  }

  assert.equal(submit(proposed), false)
  assert.deepEqual(history, original)
  assert.equal(calls, 0)

  activeOwner = '11'
  assert.equal(submit(proposed), true)
  assert.deepEqual(history, proposed)
  await t.waitFor(() => assert.equal(history[1].status, 'complete'))
  assert.equal(history[1].versions[0].content, 'answer')
  assert.equal(calls, 1)
})
