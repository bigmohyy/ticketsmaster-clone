// Browsing under steady load (docs/api-design.md 7.5, step 4e, B1-B4): fans
// arrive over 30 s, browse for DURATION, then leave (B1 A). Half are logged
// in with their generated session, half anonymous (B2 B): the logged-in
// half goes through the session lookup, its cache and the per-user read
// cap. Each walk is what a person looking for seats does, pausing 1 to 3 s
// between pages: the event page (the big event 80%, the rush event 20%,
// B3 B), the layout (revalidated with its ETag after the first visit, as a
// browser would: 304), the sections summary, one or two sections' seats,
// and the ticket list sorted one of three ways, with a page or two more.
// Then the next walk. It buys nothing.
//
// A busy answer (429, 503, a dropped connection) is counted and the fan
// waits for Retry-After before its next page. Nothing in the report fails
// a run but the SQL check (K6 A).
//
// Run by the runner, not by hand: go run ./loadtest/run browse
import http from 'k6/http';
import { sleep } from 'k6';
import exec from 'k6/execution';
import { SharedArray } from 'k6/data';
import { Counter } from 'k6/metrics';

const manifest = JSON.parse(open('/out/manifest.json'));
const FANS = parseInt(__ENV.FANS || '300', 10);
const DURATION = __ENV.DURATION || '2m';
const SERVERS = (__ENV.API_URLS || 'http://lt-api-1:8081,http://lt-api-2:8081').split(',');
const RESULTS = __ENV.RESULTS || '/out/results/browse.json';
const BIG = manifest.big_event.event_id;
const RUSH = manifest.rush_event.event_id;
const LAYOUT = manifest.layout_id;

// The first FANS fans' cookies (only the logged-in half uses them).
const fans = new SharedArray('fans', () => {
  const lines = open('/out/' + manifest.fans_file).trim().split('\n');
  if (lines[0].trim() !== 'user_id,email,cookie') {
    throw new Error('fans file: unexpected header ' + lines[0]);
  }
  return lines.slice(1, 1 + FANS).map((line) => line.trim().split(',')[2]);
});

const ENDPOINTS = [
  'GET /events/{id}',
  'GET /layouts/{id}',
  'GET /events/{id}/sections',
  'GET /events/{id}/sections/{id}',
  'GET /events/{id}/tickets',
  'GET /events/{id}/tickets (next page)',
];
const STATUSES = ['0', '200', '304', '400', '401', '403', '404', '409', '429', '500', '502', '503', '504', 'other'];
const SORTS = ['best', 'price', '-price'];

const answers = new Counter('answers'); // tags: endpoint, status
const walks = new Counter('walks'); // tags: who (fan, anonymous)

const thresholds = {};
for (const e of ENDPOINTS) {
  thresholds[`http_req_duration{endpoint:${e}}`] = ['max>=0'];
  for (const s of STATUSES) {
    thresholds[`answers{endpoint:${e},status:${s}}`] = ['count>=0'];
  }
}
for (const who of ['fan', 'anonymous']) {
  thresholds[`http_req_duration{who:${who}}`] = ['max>=0'];
  thresholds[`walks{who:${who}}`] = ['count>=0'];
}

export const options = {
  scenarios: {
    browse: {
      executor: 'ramping-vus',
      startVUs: 0,
      stages: [
        { duration: '30s', target: FANS },
        { duration: DURATION, target: FANS },
        { duration: '15s', target: 0 },
      ],
      gracefulRampDown: '15s',
    },
  },
  thresholds,
  summaryTrendStats: ['med', 'p(95)', 'p(99)', 'max'],
  // Tags that become Prometheus labels: no URL (its IDs would make a
  // series per page).
  systemTags: ['status', 'method', 'scenario', 'expected_response'],
};

let layoutETag = ''; // per fan (each virtual user keeps its own)

export default function () {
  const n = exec.vu.idInTest;
  const who = n % 2 === 1 ? 'fan' : 'anonymous';
  const headers = who === 'fan' ? { Cookie: `${manifest.session_cookie}=${fans[(n - 1) % fans.length]}` } : {};
  let turn = n % SERVERS.length;
  const server = () => SERVERS[turn++ % SERVERS.length];
  const event = Math.random() < 0.8 ? BIG : RUSH;

  const get = (path, endpoint, extra) => {
    const res = http.get(`${server()}${path}`, {
      headers: Object.assign({}, headers, extra || {}),
      tags: { endpoint, who },
      timeout: '30s',
    });
    answers.add(1, { endpoint, status: STATUSES.includes(String(res.status)) ? String(res.status) : 'other' });
    return res;
  };
  // pause is the time a person spends on a page, longer after a busy answer.
  const pause = (res) => {
    if (res && (res.status === 0 || res.status === 429 || res.status === 503)) {
      const after = parseFloat(res.headers['Retry-After']);
      sleep((after > 0 ? Math.min(after, 10) : 1) + Math.random());
      return;
    }
    sleep(1 + 2 * Math.random());
  };
  const json = (res) => {
    try {
      return res.status === 200 ? res.json() : null;
    } catch (e) {
      return null;
    }
  };

  pause(get(`/api/v1/events/${event}`, 'GET /events/{id}'));

  const layout = get(`/api/v1/layouts/${LAYOUT}`, 'GET /layouts/{id}', layoutETag ? { 'If-None-Match': layoutETag } : {});
  if (layout.status === 200 && layout.headers.Etag) {
    layoutETag = layout.headers.Etag;
  }
  pause(layout);

  const summary = get(`/api/v1/events/${event}/sections`, 'GET /events/{id}/sections');
  const open = ((json(summary) || {}).sections || []).filter((s) => s.available_tickets > 0).map((s) => s.section_id);
  pause(summary);

  const looks = open.length === 0 ? 0 : 1 + Math.floor(Math.random() * 2);
  for (let i = 0; i < looks; i++) {
    const section = open[Math.floor(Math.random() * open.length)];
    pause(get(`/api/v1/events/${event}/sections/${section}`, 'GET /events/{id}/sections/{id}'));
  }

  const sort = SORTS[Math.floor(Math.random() * SORTS.length)];
  let page = get(`/api/v1/events/${event}/tickets?sort=${sort}&limit=20`, 'GET /events/{id}/tickets');
  pause(page);
  const more = Math.floor(Math.random() * 3); // 0 to 2 more pages
  for (let i = 0; i < more; i++) {
    const cursor = (json(page) || {}).next_cursor;
    if (!cursor) break;
    page = get(`/api/v1/events/${event}/tickets?sort=${sort}&limit=20&cursor=${encodeURIComponent(cursor)}`, 'GET /events/{id}/tickets (next page)');
    pause(page);
  }
  walks.add(1, { who });
}

// handleSummary writes k6's whole summary for the runner's report.
export function handleSummary(data) {
  return {
    [RESULTS]: JSON.stringify(data, null, 2),
    stdout: `k6 finished: summary in ${RESULTS}\n`,
  };
}
