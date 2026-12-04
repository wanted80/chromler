import assert from 'node:assert/strict'
import { test } from 'node:test'

import { applyWindowInitializationFallback } from '../browser-profiles/evasions.ts'

await test('zero-sized window fallback preserves receivers and restores live native getters', () => {
  const actual = { outerWidth: 0, outerHeight: 0 }
  const browserWindow = {}
  for (const property of ['outerWidth', 'outerHeight'] as const) {
    Object.defineProperty(browserWindow, property, {
      configurable: true,
      enumerable: true,
      get() {
        if (this !== browserWindow) throw new TypeError('Illegal invocation')
        return actual[property]
      },
    })
  }
  const descriptors = Object.getOwnPropertyDescriptors(browserWindow)
  applyWindowInitializationFallback(browserWindow, { outerWidth: 1440, outerHeight: 900 })
  assert.deepEqual(Object.getOwnPropertyNames(browserWindow), ['outerWidth', 'outerHeight'])
  assert.equal(Reflect.get(browserWindow, 'outerWidth'), 1440)
  assert.equal(Reflect.get(browserWindow, 'outerHeight'), 900)
  // oxlint-disable-next-line typescript/unbound-method -- This test deliberately checks explicit receiver validation.
  const getter = Object.getOwnPropertyDescriptor(browserWindow, 'outerWidth')?.get
  assert.ok(getter)
  assert.throws(() => Reflect.apply(getter, {}, []), TypeError)

  Object.assign(actual, { outerWidth: 1440, outerHeight: 900 })
  assert.equal(Reflect.get(browserWindow, 'outerWidth'), 1440)
  assert.equal(Reflect.get(browserWindow, 'outerHeight'), 900)
  assert.deepEqual(Object.getOwnPropertyDescriptors(browserWindow), descriptors)
  actual.outerWidth = 1200
  assert.equal(Reflect.get(browserWindow, 'outerWidth'), 1200)
})

await test('valid, absent, and non-configurable window properties are left untouched', () => {
  for (const browserWindow of [
    {
      get outerWidth() {
        return 1440
      },
      get outerHeight() {
        return 900
      },
    },
    {},
    Object.defineProperty({}, 'outerWidth', { get: () => 0 }),
  ]) {
    const descriptors = Object.getOwnPropertyDescriptors(browserWindow)
    applyWindowInitializationFallback(browserWindow, { outerWidth: 1440, outerHeight: 900 })
    assert.deepEqual(Object.getOwnPropertyDescriptors(browserWindow), descriptors)
  }
})

await test('window fallback never overwrites a later application property change', () => {
  let actual = 0
  const browserWindow = {
    get outerWidth() {
      return actual
    },
  }
  applyWindowInitializationFallback(browserWindow, { outerWidth: 1440, outerHeight: 900 })
  // oxlint-disable-next-line typescript/unbound-method -- This test deliberately checks explicit receiver validation.
  const getter = Object.getOwnPropertyDescriptor(browserWindow, 'outerWidth')?.get
  assert.ok(getter)
  Object.defineProperty(browserWindow, 'outerWidth', { value: 777 })
  actual = 1200
  assert.equal(Reflect.apply(getter, browserWindow, []), 1200)
  assert.equal(browserWindow.outerWidth, 777)
})
