import '@testing-library/jest-dom';

// jsdom lacks ResizeObserver, which recharts' ResponsiveContainer needs.
class ResizeObserverStub {
  observe() {}
  unobserve() {}
  disconnect() {}
}
const g = globalThis as unknown as {
  ResizeObserver?: unknown;
  localStorage?: Storage;
};
g.ResizeObserver = g.ResizeObserver || ResizeObserverStub;

// Node 25+ defines an unbacked global localStorage stub unless --localstorage-file
// is passed, leaving localStorage.getItem undefined in Vitest + jsdom.
if (typeof g.localStorage?.getItem !== 'function') {
  const store = new Map<string, string>();
  const memoryStorage = {
    get length() {
      return store.size;
    },
    clear: () => store.clear(),
    getItem: (k: string) => store.get(k) ?? null,
    key: (i: number) => Array.from(store.keys())[i] ?? null,
    removeItem: (k: string) => {
      store.delete(k);
    },
    setItem: (k: string, v: string) => {
      store.set(k, String(v));
    },
  } as Storage;
  Object.defineProperty(globalThis, 'localStorage', {
    value: memoryStorage,
    configurable: true,
    writable: true,
  });
}
