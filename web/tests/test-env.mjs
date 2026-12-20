export function mockWindow(t, locationOverrides = {}) {
  const prevWindow = globalThis.window;
  globalThis.window = {
    location: {
      pathname: '/',
      ...locationOverrides,
    },
  };
  t.after(() => {
    if (prevWindow === undefined) delete globalThis.window;
    else globalThis.window = prevWindow;
  });
}
