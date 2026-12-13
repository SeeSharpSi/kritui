import { equal, model } from "./live";

interface Journal { released: string[]; recovered: boolean; }
interface Results { counts: number[]; requests: number; results: string[]; }

export default model<Journal, Results>(
  "parallel-tool-recovery", "tools",
  () => ({ released: [], recovered: false }),
  m => {
    if (m.recovered) return ["recover"];
    if (m.released.length === 3) return ["crash", "3"];
    return ["0", "1", "2", "crash"].filter(i => !m.released.includes(i));
  },
  (m, op) => {
    if (op === "crash" || op === "recover") m.recovered = true;
    else m.recovered = m.released.push(op) === 4;
  },
  (m, s) => {
    const wave = m.released.length >= 3;
    const complete = m.released.length === 4;
    equal(s.counts, [1, 1, 1, Number(wave)], "dispatch each reserved tool once");
    equal(s.requests, complete ? 2 : 1, "no provider continuation before batch completion");
    const results = [0, 1, 2, 3].map(i => {
      const known = complete || (wave && i < 3);
      const status = known ? `result-${i}` : i === 3 && !wave ? "unstarted" : "unknown";
      return `call-${i}:${status}`;
    });
    equal(s.results, m.recovered ? results : [], "recover exactly one ordered batch with durable prefix");
  },
);
