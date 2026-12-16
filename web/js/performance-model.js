// 「性能模式」: 高性能（默认） / 省内存. Pure single source of truth for
// high vs eco resource profiles across terminal/WebGL pools
// and the quick-open cache.
export const PERFORMANCE_MODES = Object.freeze(['high', 'eco']);
export const DEFAULT_PERFORMANCE_MODE = 'high';
export const PERFORMANCE_MODE_LABELS = Object.freeze({
  high: '高性能（默认）',
  eco: '省内存',
});

export const validPerformanceMode = (value) => PERFORMANCE_MODES.includes(value);
export const normalizePerformanceMode = (value) => (validPerformanceMode(value) ? value : DEFAULT_PERFORMANCE_MODE);

export const PERFORMANCE_PROFILES = Object.freeze({
  high: Object.freeze({
    termPool: Object.freeze({
      max: 128,
      warning: 128,
      critical: 40,
      webglMax: 12,
      webglWarning: 12,
      webglCritical: 6,
    }),
    quickOpen: Object.freeze({
      listTtlMs: 300_000, // 5 min
      cacheMax: 128,
    }),
  }),
  eco: Object.freeze({
    termPool: Object.freeze({
      max: 40,
      warning: 20,
      critical: 10,
      webglMax: 12,
      webglWarning: 6,
      webglCritical: 3,
    }),
    quickOpen: Object.freeze({
      listTtlMs: 30_000, // 30 s
      cacheMax: 32,
    }),
  }),
});

export const performanceProfile = (mode) => PERFORMANCE_PROFILES[normalizePerformanceMode(mode)];
