// Steady API traffic for the 5xx-burst scenario (TestHTTPFiveXXBurstUnderLoad).
// The test flips the app into a failing state while this runs; 5xx answers
// are expected, so they are not k6 failures (no thresholds: a non-zero exit
// means k6 itself broke, e.g. it could not reach the app).
import http from 'k6/http';
import { sleep } from 'k6';

const BASE_URL = __ENV.BASE_URL;

export const options = {
  vus: parseInt(__ENV.VUS || '10', 10),
  duration: __ENV.DURATION || '45s',
};

// 5xx is part of the scenario, not an error of the load generator.
http.setResponseCallback(http.expectedStatuses({ min: 200, max: 599 }));

export default function () {
  http.get(`${BASE_URL}/api`, { timeout: '5s' });
  sleep(0.05);
}
