import { equal, model } from "./live";

export default model<{ seq: number; rows: string[][] }, { accounts: string[][]; plaintext: number }>(
  "account-isolation", "accounts",
  () => ({ seq: 0, rows: [[], []] }),
  () => ["write1", "write2", "probe1", "probe2"],
  (m, op) => {
    if (op.startsWith("write")) {
      const id = Number(op.at(-1));
      m.rows[id - 1].push(`private-${id}-${++m.seq}`);
    }
  },
  (m, s) => {
    equal(s.accounts, m.rows, "each owner reads only their own writes");
    equal(s.plaintext, 0, "private messages are encrypted on disk");
  },
);
