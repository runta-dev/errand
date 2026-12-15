import { describe, expect, it } from "vitest";
import { cloudRunEventsPath } from "./cloudStreamPath";

describe("cloudRunEventsPath", () => {
  it("accepts only v2 Cloud Agent run event streams", () => {
    expect(cloudRunEventsPath("/v2/agents/agent-1/runs/run-1/events?after=-1")).toBe("/v2/agents/agent-1/runs/run-1/events?after=-1");
    expect(cloudRunEventsPath("/v1/agents/agent-1/runs/run-1/events?after=-1")).toBeUndefined();
    expect(cloudRunEventsPath("/v2/agents/agent-1/runs/run-1/events?after=next")).toBeUndefined();
    expect(cloudRunEventsPath("https://example.com/v2/agents/agent-1/runs/run-1/events")).toBeUndefined();
  });

  it("accepts dots, underscores and hyphens inside ids", () => {
    expect(cloudRunEventsPath("/v2/agents/agent-1.v2_beta/runs/run_1.a-b/events")).toBe("/v2/agents/agent-1.v2_beta/runs/run_1.a-b/events");
    expect(cloudRunEventsPath("/v2/agents/.hidden/runs/..run/events?after=3")).toBe("/v2/agents/.hidden/runs/..run/events?after=3");
    expect(cloudRunEventsPath("/v2/agents/a../runs/b../events")).toBe("/v2/agents/a../runs/b../events");
  });

  it("rejects dot segments that URL resolution would collapse", () => {
    for (const path of [
      "/v2/agents/../runs/run-1/events",
      "/v2/agents/./runs/run-1/events",
      "/v2/agents/agent-1/runs/../events",
      "/v2/agents/agent-1/runs/./events",
      "/v2/agents/../runs/../events?after=-1",
      "/v2/agents/../events",
      "/v2/agents/..",
      "/v2/agents/./events",
    ]) {
      expect(cloudRunEventsPath(path), path).toBeUndefined();
    }
  });
});
