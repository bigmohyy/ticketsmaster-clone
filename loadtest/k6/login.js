// Login under load (docs/api-design.md 7.5, step 4e, K4, L1 A, L2 A): every
// fan logs in once within about 10 s, as at the start of an on-sale. One
// fan in ten types a wrong password first (401), then the right one. With
// its new session cookie, each fan reads GET /me on the other server than
// the one it logged in on: a session made by one server must work on both.
//
// Each login runs argon2id on the server (20-35 ms of CPU, 19 MiB held),
// at most PASSWORD_HASH_CONCURRENCY at a time per server; over that the
// server answers 429 server_busy with Retry-After: 1. A busy answer (429,
// 503, a dropped connection) is waited out and the login tried again, for
// at most 3 minutes.
//
// Run by the runner, not by hand: go run ./loadtest/run login
import http from 'k6/http';
import { sleep } from 'k6';
import exec from 'k6/execution';
import { SharedArray } from 'k6/data';
import { Counter } from 'k6/metrics';

const manifest = JSON.parse(open('/out/manifest.json'));
const FANS = parseInt(__ENV.FANS || '500', 10);
const SERVERS = (__ENV.API_URLS || 'http://lt-api-1:8081,http://lt-api-2:8081').split(',');
const ORIGIN = __ENV.ORIGIN || 'http://loadtest.local';
const RESULTS = __ENV.RESULTS || '/out/results/login.json';
const SPREAD_S = 10; // fans start within this many seconds
const BUSY_BUDGET_MS = 3 * 60 * 1000;

// The first FANS fans' emails.
const fans = new SharedArray('fans', () => {
  const lines = open('/out/' + manifest.fans_file).trim().split('\n');
  if (lines[0].trim() !== 'user_id,email,cookie') {
    throw new Error('fans file: unexpected header ' + lines[0]);
  }
  const rows = lines.slice(1, 1 + FANS).map((line) => line.trim().split(',')[1]);
  if (rows.length !== FANS) {
    throw new Error(`fans file: ${rows.length} fans, want ${FANS}`);
  }
  return rows;
});

const ENDPOINTS = ['POST /auth/login (wrong password)', 'POST /auth/login', 'GET /me (other server)'];
const STATUSES = ['0', '200', '400', '401', '403', '404', '429', '500', '502', '503', '504', 'other'];
const OUTCOMES = ['logged_in', 'gave_up', 'failed'];

const answers = new Counter('answers'); // tags: endpoint, status
const outcomes = new Counter('fans'); // tags: outcome

const thresholds = {};
for (const e of ENDPOINTS) {
  thresholds[`http_req_duration{endpoint:${e}}`] = ['max>=0'];
  for (const s of STATUSES) {
    thresholds[`answers{endpoint:${e},status:${s}}`] = ['count>=0'];
  }
}
for (const o of OUTCOMES) {
  thresholds[`fans{outcome:${o}}`] = ['count>=0'];
}

export const options = {
  scenarios: {
    login: { executor: 'per-vu-iterations', vus: FANS, iterations: 1, maxDuration: '10m' },
  },
  thresholds,
  summaryTrendStats: ['med', 'p(95)', 'p(99)', 'max'],
  systemTags: ['status', 'method', 'scenario', 'expected_response'],
};

export default function () {
  const n = exec.vu.idInTest;
  const email = fans[n - 1];
  const done = (outcome, why) => {
    if (outcome === 'failed') {
      console.warn(`fan ${email} failed: ${why}`);
    }
    outcomes.add(1, { outcome });
  };
  const count = (res, endpoint) =>
    answers.add(1, { endpoint, status: STATUSES.includes(String(res.status)) ? String(res.status) : 'other' });
  const busy = (res) => res.status === 0 || res.status === 429 || res.status === 503;
  const wait = (res) => {
    const after = parseFloat(res.headers['Retry-After']);
    sleep((after > 0 ? Math.min(after, 10) : 1) + Math.random());
  };
  const giveUpAt = Date.now() + BUSY_BUDGET_MS;

  // login posts the credentials to one server until an answer that isn't
  // busy; returns it, or null when the fan ran out of patience.
  const login = (server, password, endpoint) => {
    for (;;) {
      const res = http.post(`${server}/api/v1/auth/login`, JSON.stringify({ email, password }), {
        headers: { 'Content-Type': 'application/json', Origin: ORIGIN },
        tags: { endpoint },
        timeout: '30s',
      });
      count(res, endpoint);
      if (!busy(res)) return res;
      if (Date.now() >= giveUpAt) return null;
      wait(res);
    }
  };

  sleep(Math.random() * SPREAD_S);
  const here = SERVERS[n % SERVERS.length];
  const there = SERVERS[(n + 1) % SERVERS.length];

  if (n % 10 === 0) {
    const wrong = login(here, manifest.password + ' (typo)', 'POST /auth/login (wrong password)');
    if (wrong === null) return done('gave_up');
    if (wrong.status !== 401) return done('failed', `wrong password answered ${wrong.status}`);
  }
  const res = login(here, manifest.password, 'POST /auth/login');
  if (res === null) return done('gave_up');
  if (res.status !== 200) return done('failed', `login ${res.status}`);

  // The cookie is Secure (__Host-), which k6's jar won't send over http:
  // read it from Set-Cookie and send it by hand.
  const set = res.cookies[manifest.session_cookie];
  if (!set || set.length === 0) return done('failed', 'no session cookie');
  const cookie = `${manifest.session_cookie}=${set[0].value}`;

  for (;;) {
    const me = http.get(`${there}/api/v1/me`, { headers: { Cookie: cookie }, tags: { endpoint: 'GET /me (other server)' }, timeout: '30s' });
    count(me, 'GET /me (other server)');
    if (me.status === 200) {
      let user = null;
      try {
        user = me.json().user;
      } catch (e) {
        // not JSON: reported below
      }
      return user && user.email === email ? done('logged_in') : done('failed', 'GET /me answered another user');
    }
    if (!busy(me) || Date.now() >= giveUpAt) return done(busy(me) ? 'gave_up' : 'failed', `GET /me ${me.status}`);
    wait(me);
  }
}

// handleSummary writes k6's whole summary for the runner's report.
export function handleSummary(data) {
  return {
    [RESULTS]: JSON.stringify(data, null, 2),
    stdout: `k6 finished: summary in ${RESULTS}\n`,
  };
}
