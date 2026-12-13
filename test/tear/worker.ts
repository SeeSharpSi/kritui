import { equal, model } from "./live";

interface Snapshot {
  messages: string[];
  calls: number;
  queued: number;
  pending: boolean;
  active: boolean;
  stopped: boolean;
  preview: string;
}

export function worker(stream: boolean) {
  return model<Snapshot & { turn: number; submitted: boolean }, Snapshot>(
    stream ? "stream-interruption" : "completion-lifecycle", stream ? "stream" : "completion",
    () => ({ turn: 0, messages: [], calls: 0, queued: 0, pending: false, active: false,
      stopped: false, preview: "", submitted: false }),
    m => {
      if (!m.active) return m.pending ? ["retry"] : ["start"];
      if (stream) return m.preview ? ["cut", "finish", "stop", "stale"] : ["chunk", "chunk", "finish", "stop"];
      if (m.queued) return ["duplicate", "finish", "fail", "stale"];
      return ["finish", "busy", "fail", "stop", "stale", ...(m.submitted ? [] : ["queue", "queue"])];
    },
    (m, op) => {
      switch (op) {
        case "start":
          m.messages.push(`question-${++m.turn}`);
          m.submitted = false;
          break;
        case "retry": break;
        case "busy": case "stale": case "duplicate": return;
        case "queue": m.submitted = true; m.queued = 1; return;
        case "chunk": m.preview = "partial"; return;
        case "finish":
          m.messages.push(stream ? "partial answer" : "answer");
          if (m.queued) {
            m.messages.push(`queued-${m.turn}`);
            m.queued = 0;
            m.calls++;
            return;
          }
          m.pending = false; m.active = false; m.preview = ""; return;
        case "stop": case "cut": case "fail":
          m.active = false; m.stopped = op === "stop"; m.pending = !m.stopped; m.preview = ""; return;
      }
      m.active = true; m.pending = true; m.stopped = false; m.calls++;
    },
    (m, s) => {
      equal(s.messages, m.messages, "only complete answers and admitted prompts persist in order");
      equal(s.calls, m.calls, "one provider request per admitted turn or explicit retry");
      equal(s.queued, m.queued, "queue survives failures without duplicates");
      equal(s.preview, m.preview, "provisional text belongs only to the live stream");
      equal([s.active,s.pending,s.stopped], [m.active,m.pending,m.stopped], "worker and durable status agree");
    },
  );
}
