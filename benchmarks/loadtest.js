import http from 'k6/http';
import { check, fail } from 'k6';
import { SharedArray } from 'k6/data';
import exec from 'k6/execution';
import { Counter, Rate, Trend } from 'k6/metrics';

// ---------------------------------------------------------------------------
// Configuration (override via `k6 run -e KEY=VALUE benchmarks/loadtest.js`)
// ---------------------------------------------------------------------------
const BASE_URL = (__ENV.BASE_URL || 'http://localhost:8000').replace(/\/+$/, '');
const SCENARIO = (__ENV.SCENARIO || 'all').toLowerCase(); // all | hot | cold | write | ratelimit
const ENABLE_RATELIMIT = (__ENV.ENABLE_RATELIMIT || 'false').toLowerCase() === 'true';

const HOT_CODE_COUNT = parseInt(__ENV.HOT_CODE_COUNT || '50', 10);
const HOT_VUS = parseInt(__ENV.HOT_VUS || '50', 10);
const HOT_DURATION = __ENV.HOT_DURATION || '30s';

const COLD_CODES_FILE = __ENV.COLD_CODES_FILE || './cold_codes.txt';
const COLD_VUS = parseInt(__ENV.COLD_VUS || '20', 10);
const COLD_MAX_ITERS = parseInt(__ENV.COLD_ITERATIONS || '5000', 10);
const COLD_MAX_DURATION = __ENV.COLD_MAX_DURATION || '30s';

const WRITE_VUS = parseInt(__ENV.WRITE_VUS || '20', 10);
const WRITE_DURATION = __ENV.WRITE_DURATION || '30s';

const RATELIMIT_VUS = parseInt(__ENV.RATELIMIT_VUS || '50', 10);
const RATELIMIT_DURATION = __ENV.RATELIMIT_DURATION || '10s';
const SUMMARY_FILE = __ENV.SUMMARY_FILE || '';

// ---------------------------------------------------------------------------
// Custom Per-Scenario Metrics
// ---------------------------------------------------------------------------
const hotLatency = new Trend('hot_redirect_duration', true);
const coldLatency = new Trend('cold_redirect_duration', true);
const writeLatency = new Trend('write_shorten_duration', true);
const rateLimitLatency = new Trend('ratelimit_duration', true);

const hotErrors = new Rate('hot_redirect_errors');
const coldErrors = new Rate('cold_redirect_errors');
const writeErrors = new Rate('write_shorten_errors');
const rateLimitedRate = new Rate('rate_limited_responses');
const retryAfterPresent = new Rate('rate_limit_retry_after_present');
const totalServerErrors = new Counter('server_5xx_errors');

// ---------------------------------------------------------------------------
// Pre-seeded Cold Codes (directly in DB, absent from Redis)
// ---------------------------------------------------------------------------
const coldCodes = new SharedArray('cold_codes', function () {
  if (SCENARIO !== 'all' && SCENARIO !== 'cold') {
    return [];
  }
  try {
    const raw = open(COLD_CODES_FILE);
    return raw
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter((line) => line.length > 0);
  } catch (e) {
    return [];
  }
});

// ---------------------------------------------------------------------------
// Scenario Definitions
// ---------------------------------------------------------------------------
function buildScenarios() {
  const scenarios = {};
  const runAll = SCENARIO === 'all';

  if (runAll || SCENARIO === 'hot') {
    scenarios.hot_redirects = {
      executor: 'constant-vus',
      vus: HOT_VUS,
      duration: HOT_DURATION,
      startTime: '0s',
      exec: 'hotRedirect',
      tags: { scenario: 'hot_redirects' },
    };
  }

  if (runAll || SCENARIO === 'cold') {
    const iters = coldCodes.length > 0 ? Math.min(COLD_MAX_ITERS, coldCodes.length) : 1;
    scenarios.cold_redirects = {
      executor: 'shared-iterations',
      vus: Math.min(COLD_VUS, iters),
      iterations: iters,
      maxDuration: COLD_MAX_DURATION,
      startTime: runAll ? '35s' : '0s',
      exec: 'coldRedirect',
      tags: { scenario: 'cold_redirects' },
    };
  }

  if (runAll || SCENARIO === 'write') {
    scenarios.write_throughput = {
      executor: 'constant-vus',
      vus: WRITE_VUS,
      duration: WRITE_DURATION,
      startTime: runAll ? '70s' : '0s',
      exec: 'writeShorten',
      tags: { scenario: 'write_throughput' },
    };
  }

  if (SCENARIO === 'ratelimit' || (runAll && ENABLE_RATELIMIT)) {
    scenarios.rate_limit_burst = {
      executor: 'constant-vus',
      vus: RATELIMIT_VUS,
      duration: RATELIMIT_DURATION,
      startTime: runAll ? '105s' : '0s',
      exec: 'rateLimitBurst',
      tags: { scenario: 'rate_limit_burst' },
    };
  }

  if (Object.keys(scenarios).length === 0) {
    throw new Error(`Unknown SCENARIO="${SCENARIO}". Expected one of: all, hot, cold, write, ratelimit`);
  }

  return scenarios;
}

export const options = {
  scenarios: buildScenarios(),
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max', 'count'],
  thresholds: {
    server_5xx_errors: ['count==0'],
    ...(SCENARIO === 'all' || SCENARIO === 'hot'
      ? {
          hot_redirect_errors: ['rate<0.01'],
          hot_redirect_duration: ['p(95)<50', 'p(99)<150'],
        }
      : {}),
    ...(SCENARIO === 'all' || SCENARIO === 'cold'
      ? {
          cold_redirect_errors: ['rate<0.01'],
        }
      : {}),
    ...(SCENARIO === 'all' || SCENARIO === 'write'
      ? {
          write_shorten_errors: ['rate<0.01'],
        }
      : {}),
  },
};

// ---------------------------------------------------------------------------
// Setup: Health Check + Pre-warm Hot Keys via POST /shorten (Write-Through)
// ---------------------------------------------------------------------------
export function setup() {
  const healthRes = http.get(`${BASE_URL}/health`, { tags: { name: 'health_check' } });
  if (healthRes.status !== 200) {
    fail(`Health check failed at ${BASE_URL}/health: status=${healthRes.status}`);
  }

  if ((SCENARIO === 'all' || SCENARIO === 'cold') && coldCodes.length === 0) {
    fail(
      `No cold codes found at "${COLD_CODES_FILE}". Run "go run ./benchmarks/seed_cold.go -count 10000" first.`
    );
  }

  const hotCodes = [];
  if (SCENARIO === 'all' || SCENARIO === 'hot') {
    for (let i = 0; i < HOT_CODE_COUNT; i++) {
      const payload = JSON.stringify({
        long_url: `https://example.com/hot-benchmark-target/${i}`,
      });
      const res = http.post(`${BASE_URL}/shorten`, payload, {
        headers: { 'Content-Type': 'application/json' },
        tags: { name: 'setup_seed_hot' },
      });
      if (res.status !== 201) {
        fail(`Failed seeding hot URL #${i}: status=${res.status} body=${res.body}`);
      }
      const body = res.json();
      if (!body || !body.short_url) {
        fail(`Unexpected POST /shorten response during setup: ${res.body}`);
      }
      const code = body.short_url.split('/').pop();
      hotCodes.push(code);
    }

    // Touch each hot key once with redirects: 0 to verify cache readiness
    for (let i = 0; i < hotCodes.length; i++) {
      const warmRes = http.get(`${BASE_URL}/${hotCodes[i]}`, {
        redirects: 0,
        tags: { name: 'setup_verify_hot' },
      });
      if (warmRes.status !== 307) {
        fail(`Warmup GET /${hotCodes[i]} expected 307, got ${warmRes.status}`);
      }
    }
  }

  return { hotCodes };
}

// ---------------------------------------------------------------------------
// Scenario A: Hot-Path Redirects (GET /{short_code} hitting Redis)
// ---------------------------------------------------------------------------
export function hotRedirect(data) {
  const codes = data.hotCodes;
  const code = codes[(exec.vu.idInTest + exec.vu.iterationInScenario) % codes.length];

  const res = http.get(`${BASE_URL}/${code}`, {
    redirects: 0,
    tags: { name: 'GET /:short_code (hot)' },
  });

  hotLatency.add(res.timings.duration);
  if (res.status >= 500) {
    totalServerErrors.add(1);
  }

  const location = res.headers['Location'] || res.headers['location'] || '';
  const ok = check(res, {
    'hot status is 307': (r) => r.status === 307,
    'hot has Location header': () => location.length > 0,
  });
  hotErrors.add(!ok);
}

// ---------------------------------------------------------------------------
// Scenario B: Cold-Path Redirects (GET /{short_code} missing Redis -> DB + SET)
// ---------------------------------------------------------------------------
export function coldRedirect() {
  const idx = exec.scenario.iterationInTest;
  if (idx >= coldCodes.length) {
    return;
  }
  const code = coldCodes[idx];

  const res = http.get(`${BASE_URL}/${code}`, {
    redirects: 0,
    tags: { name: 'GET /:short_code (cold)' },
  });

  coldLatency.add(res.timings.duration);
  if (res.status >= 500) {
    totalServerErrors.add(1);
  }

  const location = res.headers['Location'] || res.headers['location'] || '';
  const ok = check(res, {
    'cold status is 307': (r) => r.status === 307,
    'cold has Location header': () => location.length > 0,
  });
  coldErrors.add(!ok);
}

// ---------------------------------------------------------------------------
// Scenario C: Write Throughput (POST /shorten)
// ---------------------------------------------------------------------------
export function writeShorten() {
  const payload = JSON.stringify({
    long_url: `https://example.com/bench/${exec.vu.idInTest}/${exec.vu.iterationInScenario}/${Date.now()}`,
  });

  const res = http.post(`${BASE_URL}/shorten`, payload, {
    headers: { 'Content-Type': 'application/json' },
    tags: { name: 'POST /shorten' },
  });

  writeLatency.add(res.timings.duration);
  if (res.status >= 500) {
    totalServerErrors.add(1);
  }

  let hasShortURL = false;
  if (res.status === 201) {
    try {
      const parsed = res.json();
      hasShortURL = Boolean(parsed && parsed.short_url && parsed.short_url.startsWith(BASE_URL));
    } catch (_) {
      hasShortURL = false;
    }
  }

  const ok = check(res, {
    'write status is 201': (r) => r.status === 201,
    'write returns short_url': () => hasShortURL,
  });
  writeErrors.add(!ok);
}

// ---------------------------------------------------------------------------
// Scenario D: Rate-Limit Enforcement Burst (429 Verification)
// ---------------------------------------------------------------------------
export function rateLimitBurst() {
  const payload = JSON.stringify({
    long_url: `https://example.com/ratelimit/${exec.vu.idInTest}/${exec.vu.iterationInScenario}`,
  });

  const res = http.post(`${BASE_URL}/shorten`, payload, {
    headers: { 'Content-Type': 'application/json' },
    tags: { name: 'POST /shorten (ratelimit)' },
  });

  rateLimitLatency.add(res.timings.duration);
  if (res.status >= 500) {
    totalServerErrors.add(1);
  }

  const is429 = res.status === 429;
  rateLimitedRate.add(is429);

  if (is429) {
    const retryAfter = res.headers['Retry-After'] || res.headers['retry-after'] || '';
    retryAfterPresent.add(retryAfter.length > 0);
  }

  check(res, {
    'ratelimit status is 201 or 429': (r) => r.status === 201 || r.status === 429,
  });
}

// ---------------------------------------------------------------------------
// Summary Output (Console Table + Optional JSON Artifact)
// ---------------------------------------------------------------------------
function fmtMs(val) {
  return typeof val === 'number' ? val.toFixed(2) : '-';
}

function formatTrendRow(label, metric) {
  if (!metric || !metric.values) {
    return null;
  }
  const v = metric.values;
  return `${label.padEnd(22)} | count=${String(v.count || 0).padEnd(6)} | avg=${fmtMs(v.avg).padStart(6)}ms | p50=${fmtMs(v.med).padStart(6)}ms | p95=${fmtMs(v['p(95)']).padStart(6)}ms | p99=${fmtMs(v['p(99)']).padStart(6)}ms | max=${fmtMs(v.max).padStart(6)}ms`;
}

export function handleSummary(data) {
  const m = data.metrics || {};
  const lines = [
    '',
    '==================== URL SHORTENER k6 BENCHMARK SUMMARY ====================',
    `Target: ${BASE_URL} | Scenario: ${SCENARIO} | Total Duration: ${((data.state && data.state.testRunDurationMs) / 1000 || 0).toFixed(2)}s`,
  ];

  if (m.http_reqs && m.http_reqs.values) {
    lines.push(
      `HTTP Requests: ${m.http_reqs.values.count} (${m.http_reqs.values.rate.toFixed(2)} req/s)`
    );
  }
  if (m.http_req_failed && m.http_req_failed.values) {
    lines.push(`HTTP Req Failed Rate: ${(m.http_req_failed.values.rate * 100).toFixed(3)}%`);
  }

  lines.push('----------------------------------------------------------------------------');
  const rows = [
    formatTrendRow('Hot Redirect (GET)', m.hot_redirect_duration),
    formatTrendRow('Cold Redirect (GET)', m.cold_redirect_duration),
    formatTrendRow('Write Shorten (POST)', m.write_shorten_duration),
    formatTrendRow('Rate-Limit Burst', m.ratelimit_duration),
    formatTrendRow('All HTTP Reqs', m.http_req_duration),
  ].filter(Boolean);
  lines.push(...rows);

  if (m.rate_limited_responses && m.rate_limited_responses.values) {
    lines.push(
      `429 Rate-Limited Ratio: ${(m.rate_limited_responses.values.rate * 100).toFixed(2)}%`
    );
  }
  lines.push('============================================================================');
  lines.push('');

  const outputs = {
    stdout: lines.join('\n'),
  };

  if (SUMMARY_FILE) {
    outputs[SUMMARY_FILE] = JSON.stringify(data, null, 2);
  }

  return outputs;
}
