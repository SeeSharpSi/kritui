import { equal, model } from "./live";

interface History {
  seq: number;
  active: string[];
  undone: string[];
  checkpoints: string[];
}

interface Page {
  messages: string[];
  hidden: number;
  checkpoint: boolean;
  valid: boolean;
  keep: string;
}

export default model<History, Page>(
  "compaction-branches", "history",
  () => ({ seq: 4, active: ["question-1", "question-2", "question-3", "question-4"], undone: [], checkpoints: [] }),
  m => [
    "append",
    ...(m.active.length > 1 ? ["undo", "compact"] : []),
    ...(m.undone.length ? ["redo"] : []),
  ],
  (m, op) => {
    switch (op) {
      case "append":
        m.active.push(`question-${++m.seq}`);
        m.undone = [];
        break;
      case "undo": m.undone.push(m.active.pop()!); break;
      case "redo": m.active.push(m.undone.pop()!); break;
      case "compact": m.checkpoints.push(m.active.at(-1)!); break;
    }
  },
  (m, s) => {
    const keep = m.checkpoints.findLast(text => m.active.includes(text)) ?? "";
    equal(s.messages, m.active, "compaction preserves active messages");
    equal(s.hidden, m.undone.length, "redo stack follows current branch");
    equal([s.checkpoint, s.valid, s.keep], [!!keep, !!keep, keep], "latest applicable checkpoint survives branch changes");
  },
);
