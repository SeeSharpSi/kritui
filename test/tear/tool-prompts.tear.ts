import { assert, choice, host, test } from "@anomaly/tear/mbt";

import {
  closeTrial,
  freshTrial,
  runFixture,
  type FixtureAction as InboxFixtureAction,
  type FixtureSnapshot,
} from "./inbox.tear.ts";

const PLANTED_BUG = "webfetch-leak";

type FixtureTrial = Awaited<ReturnType<typeof freshTrial>>;

type SetToolPrompt = {
  op: "set-tool-prompt";
  tool: string;
  text: string;
};

type SelectToolPrompts = {
  op: "select-tool-prompts";
  tools: string[];
};

type SnapshotAction = {
  op: "snapshot";
};

type FixtureAction = SetToolPrompt | SelectToolPrompts | SnapshotAction;

type Selection = {
  texts: string[];
};

type Act = {
  fixture: FixtureAction;
};

type FixtureApp = {
  trial: FixtureTrial;
  plantedBug: boolean;
};

const MCP_CAPABILITY = "mcp_server_0123456789abcdef";
const SHARED_TEXT = "Shared memo.";
const FETCH_TEXT = "Fetch pages.";
const DOCS_TEXT = "Consult docs first.";

function sendFixture<T>(trial: FixtureTrial, action: FixtureAction): Promise<T> {
  // The sibling's action union names only the actions its own test uses; the
  // Go fixture already dispatches these tool-prompt operations.
  return runFixture<T>(trial, action as unknown as InboxFixtureAction);
}

const fixtureHost = host<FixtureApp, FixtureAction, unknown, FixtureSnapshot>({
  async open(ctx) {
    return {
      trial: await freshTrial(),
      plantedBug: ctx.bug === PLANTED_BUG,
    };
  },

  async act(app, action) {
    if (action.op !== "select-tool-prompts") {
      return sendFixture(app.trial, action);
    }

    const selected = await sendFixture<Selection>(app.trial, action);
    if (!app.plantedBug) {
      return selected;
    }

    // Dormant unless --plant-bug selects this test's bug. This injects a
    // synthetic extra selection that is absent from the stored prompt map; it
    // is not a claim that webfetch was omitted from the submitted tool names.
    // It makes the selection assertion fail and replay shrink to the first select.
    return { ...selected, texts: [...selected.texts, "webfetch prompt leaked."] };
  },

  async observe(app) {
    return sendFixture<FixtureSnapshot>(app.trial, { op: "snapshot" });
  },

  async close(app) {
    await closeTrial(app.trial);
  },
});

const WRITE_ROUNDS: readonly (readonly FixtureAction[])[] = [
  [
    { op: "set-tool-prompt", tool: "websearch", text: SHARED_TEXT },
    { op: "set-tool-prompt", tool: MCP_CAPABILITY, text: SHARED_TEXT },
  ],
  [
    { op: "set-tool-prompt", tool: "webfetch", text: FETCH_TEXT },
    { op: "set-tool-prompt", tool: "websearch", text: "   " },
  ],
  [
    { op: "set-tool-prompt", tool: "webfetch", text: SHARED_TEXT },
    { op: "set-tool-prompt", tool: MCP_CAPABILITY, text: "" },
  ],
  [
    { op: "set-tool-prompt", tool: MCP_CAPABILITY, text: DOCS_TEXT },
    { op: "set-tool-prompt", tool: "webfetch", text: SHARED_TEXT },
  ],
];

const SELECT_ROUNDS: readonly (readonly string[])[] = [
  [MCP_CAPABILITY, "websearch", "webfetch", "websearch", MCP_CAPABILITY],
  ["websearch", "webfetch", MCP_CAPABILITY, "git_log", "websearch", "webfetch", MCP_CAPABILITY],
  ["webfetch", "websearch", MCP_CAPABILITY, "webfetch", MCP_CAPABILITY],
  [MCP_CAPABILITY, "webfetch", "websearch", "git_diff", "webfetch", MCP_CAPABILITY],
];

function expectedTexts(prompts: Record<string, string>, tools: readonly string[]): string[] {
  const texts: string[] = [];
  for (const tool of tools) {
    const text = (prompts[tool] ?? "").trim();
    if (text === "" || texts.includes(text)) {
      continue;
    }
    texts.push(text);
  }
  return texts;
}

export default test<Act, undefined, { fixture: typeof fixtureHost }>({
  id: "tool-prompt-selection",
  description: "Tool prompts follow enabled tool order, omit disabled and blank prompts, and deduplicate text.",
  maxSteps: 8,
  concurrency: 2,
  bug: PLANTED_BUG,
  hosts: { fixture: fixtureHost },

  choices(w) {
    // Writes and reads never share a round: a select is only offered at quiet
    // after a write round, so its reply can be compared with the same snapshot.
    // choices sees the step it is about to make, so the first one is step 1.
    const step = w.step - 1;
    const round = Math.floor(step / 2);
    if (round >= WRITE_ROUNDS.length) {
      return [];
    }
    if (step % 2 === 0) {
      return WRITE_ROUNDS[round].map((action) => choice({ fixture: action }));
    }
    const tools = SELECT_ROUNDS[round];
    return [choice({ fixture: { op: "select-tool-prompts", tools: [...tools] } })];
  },

  reply(w, sent, reply) {
    const action = sent.action;
    if (action.op !== "select-tool-prompts") {
      return;
    }

    const texts = (reply as Selection).texts;
    const expected = expectedTexts(w.snapshots.fixture.toolPrompts, action.tools);
    assert(
      texts.length === expected.length && texts.every((text, index) => text === expected[index]),
      "selection follows observed tool prompts",
      `tools ${JSON.stringify(action.tools)} selected ${JSON.stringify(texts)}, want ${JSON.stringify(expected)} from ${JSON.stringify(w.snapshots.fixture.toolPrompts)}`,
    );
  },

  check(w) {
    const snapshot = w.snapshots.fixture;
    if (w.step === 0) {
      assert(
        Object.keys(snapshot.toolPrompts).length === 0,
        "observed tool prompts are canonical",
        `trial starts with ${JSON.stringify(snapshot.toolPrompts)}, want no tool prompts`,
      );
    }
    for (const [tool, text] of Object.entries(snapshot.toolPrompts)) {
      assert(
        text !== "" && text === text.trim(),
        "observed tool prompts are canonical",
        `tool ${JSON.stringify(tool)} has ${JSON.stringify(text)}, want a nonblank trimmed prompt`,
      );
    }
  },
});
