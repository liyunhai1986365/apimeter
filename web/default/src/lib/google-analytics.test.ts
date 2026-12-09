import assert from 'node:assert/strict'
import { restoreBrowserGlobalsAfterEach } from '../../tests/browser-globals'
import { beforeEach, describe, test } from 'node:test'
import {
  applyGoogleAnalytics,
  normalizeGoogleAnalyticsId,
  trackPurchase,
  trackSignUp,
} from './google-analytics'

class FakeScriptElement {
  id = ''
  src = ''
  async = false
  dataset: Record<string, string> = {}

  remove() {
    fakeElements.delete(this.id)
  }
}

const fakeElements = new Map<string, FakeScriptElement>()

class FakeStorage implements Storage {
  private readonly values = new Map<string, string>()

  get length() {
    return this.values.size
  }

  clear() {
    this.values.clear()
  }

  getItem(key: string) {
    return this.values.get(key) ?? null
  }

  key(index: number) {
    return Array.from(this.values.keys())[index] ?? null
  }

  removeItem(key: string) {
    this.values.delete(key)
  }

  setItem(key: string, value: string) {
    this.values.set(key, value)
  }
}

function installFakeDom() {
  fakeElements.clear()
  const head = {
    appendChild(element: FakeScriptElement) {
      fakeElements.set(element.id, element)
      return element
    },
  }

  globalThis.window = {
    dataLayer: [],
    localStorage: new FakeStorage(),
    location: {
      pathname: '/',
      search: '',
    },
  } as unknown as Window & typeof globalThis
  globalThis.document = {
    head,
    createElement: () => new FakeScriptElement(),
    getElementById: (id: string) => fakeElements.get(id) ?? null,
  } as unknown as Document
  globalThis.HTMLScriptElement =
    FakeScriptElement as unknown as typeof HTMLScriptElement
}

describe('normalizeGoogleAnalyticsId', () => {
  test('normalizes valid GA4 measurement IDs', () => {
    assert.equal(normalizeGoogleAnalyticsId(' g-6b94bx72ew '), 'G-6B94BX72EW')
  })

  test('rejects script code and legacy IDs', () => {
    assert.equal(normalizeGoogleAnalyticsId('<script>alert(1)</script>'), '')
    assert.equal(normalizeGoogleAnalyticsId('UA-12345-1'), '')
  })
})

describe('applyGoogleAnalytics', () => {
  restoreBrowserGlobalsAfterEach()

  beforeEach(installFakeDom)

  test('loads and configures gtag once for the current measurement ID', () => {
    applyGoogleAnalytics('G-6B94BX72EW')
    applyGoogleAnalytics('G-6B94BX72EW')

    const script = fakeElements.get('google-analytics-script')
    assert.equal(
      script?.src,
      'https://www.googletagmanager.com/gtag/js?id=G-6B94BX72EW'
    )
    assert.equal(script?.async, true)
    const dataLayer = (window as unknown as Window & { dataLayer: unknown[] })
      .dataLayer
    assert.equal(dataLayer.length, 2)
    assert.equal(
      Object.prototype.toString.call(dataLayer[0]),
      '[object Arguments]'
    )
    assert.equal(
      Object.prototype.toString.call(dataLayer[1]),
      '[object Arguments]'
    )
    assert.equal(Array.isArray(dataLayer[0]), false)
    assert.equal(Array.isArray(dataLayer[1]), false)
    assert.equal(Array.from(dataLayer[0] as IArguments)[0], 'js')
    assert.deepEqual(Array.from(dataLayer[1] as IArguments), [
      'config',
      'G-6B94BX72EW',
    ])
  })

  test('removes the loader when analytics is disabled', () => {
    applyGoogleAnalytics('G-6B94BX72EW')
    applyGoogleAnalytics('')

    assert.equal(fakeElements.get('google-analytics-script'), undefined)
    assert.equal(
      (window as unknown as Record<string, unknown>)['ga-disable-G-6B94BX72EW'],
      true
    )
  })

  test('queues conversion events until analytics is configured', () => {
    trackSignUp('password')
    trackPurchase({
      transactionId: 'ref_123',
      value: 19.99,
      currency: 'usd',
    })

    applyGoogleAnalytics('G-6B94BX72EW')

    const dataLayer = (window as unknown as Window & { dataLayer: unknown[] })
      .dataLayer
    assert.deepEqual(Array.from(dataLayer[2] as IArguments), [
      'event',
      'sign_up',
      { method: 'password' },
    ])
    assert.deepEqual(Array.from(dataLayer[3] as IArguments), [
      'event',
      'purchase',
      {
        transaction_id: 'ref_123',
        value: 19.99,
        currency: 'USD',
        payment_type: 'stripe',
        items: [
          {
            item_id: 'stripe_payment',
            item_name: 'Stripe payment',
            price: 19.99,
            quantity: 1,
          },
        ],
      },
    ])
  })

  test('deduplicates purchase events in the current page session', () => {
    applyGoogleAnalytics('G-6B94BX72EW')
    const purchase = {
      transactionId: 'ref_deduplicated',
      value: 9.5,
      currency: 'USD',
    }

    trackPurchase(purchase)
    trackPurchase(purchase)

    const events = (
      window as unknown as Window & { dataLayer: IArguments[] }
    ).dataLayer.filter((entry) => Array.from(entry)[1] === 'purchase')
    assert.equal(events.length, 1)
  })

  test('keeps SEM attribution across auth and payment redirects', () => {
    Object.assign(window.location, {
      pathname: '/pricing/gpt-5',
      search:
        '?gclid=raw-click-id&utm_campaign=hot-model-api&utm_term=gpt+api&campaign_id=24089073282&adgroup_id=123&device=m',
    })
    applyGoogleAnalytics('G-6B94BX72EW')

    Object.assign(window.location, {
      pathname: '/sign-up',
      search: '',
    })
    trackSignUp('password')
    trackPurchase({
      transactionId: 'ref_attributed',
      value: 29,
      currency: 'cny',
    })

    const events = (
      window as unknown as Window & { dataLayer: IArguments[] }
    ).dataLayer.map((entry) => Array.from(entry))
    assert.deepEqual(events[2], [
      'event',
      'sign_up',
      {
        method: 'password',
        sem_source: 'google',
        sem_medium: 'cpc',
        sem_campaign: 'hot-model-api',
        sem_term: 'gpt api',
        campaign_id: '24089073282',
        ad_group_id: '123',
        device: 'm',
        click_id_type: 'gclid',
        attribution_landing_path: '/pricing/gpt-5',
      },
    ])
    assert.deepEqual(events[3], [
      'event',
      'purchase',
      {
        transaction_id: 'ref_attributed',
        value: 29,
        currency: 'CNY',
        payment_type: 'stripe',
        sem_source: 'google',
        sem_medium: 'cpc',
        sem_campaign: 'hot-model-api',
        sem_term: 'gpt api',
        campaign_id: '24089073282',
        ad_group_id: '123',
        device: 'm',
        click_id_type: 'gclid',
        attribution_landing_path: '/pricing/gpt-5',
        items: [
          {
            item_id: 'stripe_payment',
            item_name: 'Stripe payment',
            price: 29,
            quantity: 1,
          },
        ],
      },
    ])

    const stored = window.localStorage.getItem('marketing-attribution-v1')
    assert.ok(stored)
    assert.equal(stored.includes('raw-click-id'), false)
  })
})
