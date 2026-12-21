// Concurrent orders that all lock the same row (TestMySQLLockContentionUnderLoad).
// With the 3s latency toxic on the app's DB path each transaction holds the
// row lock for several seconds, so the other VUs queue on InnoDB row lock
// waits. Slow or failed requests are expected; there are no thresholds.
import http from 'k6/http';

const BASE_URL = __ENV.BASE_URL;

export const options = {
  vus: parseInt(__ENV.VUS || '8', 10),
  duration: __ENV.DURATION || '60s',
};

http.setResponseCallback(http.expectedStatuses({ min: 200, max: 599 }));

export default function () {
  http.get(`${BASE_URL}/order`, { timeout: '90s' });
}
