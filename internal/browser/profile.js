// Chromium may ignore the selected platform in workers. A frame also loses
// its CDP settings on detach, even if a script retained its navigator.
({platform, webgl, outerWidth, outerHeight}) => {
  // The initial tab can be ready while a new document still reports a
  // zero-sized window. Restore Chromium's getter as soon as it has a size.
  if (typeof window !== 'undefined' && window === window.top) {
    for (const [field, size] of Object.entries({outerWidth, outerHeight})) {
      const property = Object.getOwnPropertyDescriptor(window, field)
      if (!property?.configurable || !property.get || window[field] !== 0) continue
      const get = new Proxy(property.get, {
        apply(original, receiver, args) {
          const value = Reflect.apply(original, receiver, args)
          if (receiver !== window) return value
          if (value === 0) return size
          if (Object.getOwnPropertyDescriptor(window, field)?.get === get) {
            Object.defineProperty(window, field, property)
          }
          return value
        }
      })
      Object.defineProperty(window, field, {...property, get})
    }
  }
  const frame = typeof window !== 'undefined' && window !== window.top
  if (frame || navigator.platform !== platform) {
    const prototype = Object.getPrototypeOf(navigator)
    const fields = frame ? ['platform', 'appVersion', 'language', 'languages', 'userAgent', 'vendor'] : ['platform']
    for (const field of fields) {
      const property = Object.getOwnPropertyDescriptor(prototype, field)
      if (!property?.configurable || !property.get) continue
      const value = field === 'platform' ? platform : navigator[field]
      Object.defineProperty(prototype, field, {
        ...property,
        get: new Proxy(property.get, {
          apply(get, receiver, args) {
            Reflect.apply(get, receiver, args)
            return value
          }
        })
      })
    }
  }

  // WEBGL_debug_renderer_info exposes these two strings only after the
  // extension is enabled. Chromium still owns the context and all rendering.
  if (!webgl) return
  const UNMASKED_VENDOR_WEBGL = 0x9245
  const UNMASKED_RENDERER_WEBGL = 0x9246
  for (const context of [globalThis.WebGLRenderingContext, globalThis.WebGL2RenderingContext]) {
    if (!context) continue
    const property = Object.getOwnPropertyDescriptor(context.prototype, 'getParameter')
    if (typeof property?.value !== 'function') continue
    Object.defineProperty(context.prototype, 'getParameter', {
      ...property,
      value: new Proxy(property.value, {
        apply(getParameter, receiver, args) {
          const value = Reflect.apply(getParameter, receiver, args)
          if (typeof value !== 'string') return value
          if (args[0] === UNMASKED_VENDOR_WEBGL) return webgl.vendor
          if (args[0] === UNMASKED_RENDERER_WEBGL) return webgl.renderer
          return value
        }
      })
    })
  }
}
