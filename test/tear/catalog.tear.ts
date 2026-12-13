import { equal, model } from "./live";

interface Cache {
  owner: number;
  key: string;
  warm: string[];
  requests: number;
  readers: number;
}

export default model<Cache, { results: string[]; requests: number }>(
  "provider-cache", "catalog",
  () => ({ owner: 1, key: "alpha", warm: ["1:alpha"], requests: 1, readers: 1 }),
  () => ["read", "burst", "rotate", "switch", "stale", "outage"],
  (m, op) => {
    if (op === "rotate") m.key = m.key === "alpha" ? "beta" : "alpha";
    if (op === "switch") m.owner = 3 - m.owner;
    m.readers = ["burst", "rotate", "switch"].includes(op) ? 12 : 1;
    const scope = `${m.owner}:${m.key}`;
    if (!m.warm.includes(scope)) {
      m.warm.push(scope);
      m.requests++;
    } else if (op === "stale" || op === "outage") m.requests++;
  },
  (m, s) => {
    equal(s.results, Array(m.readers).fill(m.key), "readers see matching credential metadata even during outage");
    equal(s.requests, m.requests, "one discovery per cold scope or refresh");
  },
);
