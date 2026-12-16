import { describe, expect, it } from "vitest";
import type { PermissionRequest } from "../../api/runs";
import { autoApprovedRecord } from "./autoApproved";

const rec = (rule: string, tool: string, args: unknown) =>
  ({
    matched_rule: rule,
    raw_input: { tool, arguments: args },
  }) as unknown as PermissionRequest;

describe("autoApprovedRecord", () => {
  const records = [
    rec("hal:approval", "shell", { command: "echo one" }),
    rec("hal:auto-mode", "shell", { command: "echo two", stdin: "x" }),
  ];
  it("finds the auto-mode record of the same tool and arguments, ignoring key order", () => {
    const call = {
      title: "mcp__hal__shell",
      raw_input: { stdin: "x", command: "echo two" },
    };
    expect(autoApprovedRecord(call, records)).toBe(records[1]);
  });
  it("does not mark a call a user approved", () => {
    const call = {
      title: "mcp__hal__shell",
      raw_input: { command: "echo one" },
    };
    expect(autoApprovedRecord(call, records)).toBeUndefined();
  });
  it("does not match another tool", () => {
    const call = {
      title: "mcp__hal__fs_write",
      raw_input: { command: "echo two", stdin: "x" },
    };
    expect(autoApprovedRecord(call, records)).toBeUndefined();
  });
});
