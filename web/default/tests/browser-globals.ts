import { afterEach, beforeEach } from 'node:test'

export function restoreBrowserGlobalsAfterEach() {
  const keys = ['window', 'document', 'HTMLScriptElement'] as const
  const originals = new Map<string, PropertyDescriptor | undefined>()
  beforeEach(() => {
    for (const key of keys) {
      originals.set(key, Object.getOwnPropertyDescriptor(globalThis, key))
    }
  })
  afterEach(() => {
    for (const [key, descriptor] of originals) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else Reflect.deleteProperty(globalThis, key)
    }
  })
}
