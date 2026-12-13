import { assert, host, test } from "@anomaly/tear/mbt";
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";

// The test binary expects the same working directory as go test ./internal/app.
// One line in, one observation out. No process restart between actions.
async function open<S>(mode: string) {
  const child = spawn(fileURLToPath(new URL("../../node_modules/.cache/kritui-live", import.meta.url)),
    ["-test.run=^TestTearHost$", "-test.timeout=30s"], {
      cwd: fileURLToPath(new URL("../../internal/app", import.meta.url)),
      env: { KRITUI_TEAR_MODEL: mode, TMPDIR: process.env.TMPDIR, PATH: process.env.PATH },
      stdio: ["pipe", "pipe", "pipe"],
    });
  const exited = new Promise<number | null>((resolve, reject) => {
    child.on("error", reject);
    child.on("close", resolve);
  });
  const lines = createInterface({ input: child.stdout })[Symbol.asyncIterator]();
  let diagnostics = "";
  child.stderr.on("data", data => { diagnostics = (diagnostics + data).slice(-3000); });
  async function send(op: string): Promise<S> {
    child.stdin.write(op + "\n");
    const line = await lines.next();
    if (line.done || !line.value.startsWith("{")) {
      throw new Error(`${mode}/${op}: ${line.value ?? "unexpected EOF"} ${diagnostics}`);
    }
    return JSON.parse(line.value);
  }
  async function close() {
    child.stdin.end();
    const code = await exited;
    if (code !== 0) throw new Error(`${mode} exited ${code}: ${diagnostics}`);
  }
  try {
    return { snapshot: await send("observe"), send, close };
  } catch (error) {
    child.stdin.end();
    await exited;
    throw error;
  }
}

// Each action advances the Go worker to a known boundary. Tear varies the
// ordering of those boundaries; it does not schedule arbitrary Go instructions.
export function model<M,S>(id: string, mode: string, initial: () => M,
  choices: (m: M) => string[], update: (m: M, op: string) => void,
  verify: (m: M, s: S) => void) {
  const app = host<Awaited<ReturnType<typeof open<S>>>,string,void,S>({
    open: () => open<S>(mode),
    async act(app, op) { app.snapshot = await app.send(op); },
    observe: app => app.snapshot,
    close: app => app.close(),
  });
  return test<string,M,{app: typeof app}>({
    id, maxSteps: 12, hosts: { app }, state: initial,
    choices: w => choices(w.state).map(action => ({ action })),
    act(w, op) {
      update(w.state, op);
      w.hosts.app.send(op);
    },
    check(w) { verify(w.state as M, w.snapshots.app); },
  });
}

export function equal(actual: unknown, expected: unknown, rule: string) {
  assert(JSON.stringify(actual) === JSON.stringify(expected), rule,
    `got ${JSON.stringify(actual)}, expected ${JSON.stringify(expected)}`);
}
