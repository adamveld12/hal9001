import type { PermissionRequest } from "../../api/runs";

/** The matched rule of a permission request that a conversation's auto approval mode allowed. */
export const AUTO_APPROVE_RULE = "hal:auto-mode";

function canonical(v: unknown): string {
  if (Array.isArray(v)) return `[${v.map(canonical).join(",")}]`;
  if (v && typeof v === "object") {
    const o = v as Record<string, unknown>;
    return `{${Object.keys(o)
      .sort()
      .map((k) => `${JSON.stringify(k)}:${canonical(o[k])}`)
      .join(",")}}`;
  }
  return JSON.stringify(v) ?? "null";
}

/**
 * The record that shows a tool call was approved by auto approval mode: the hal tool of that name, called with the
 * same arguments. The agent's tool call and hal's permission request share no id, so this is the only link.
 */
export function autoApprovedRecord(
  call: { title: string; raw_input?: unknown },
  records: readonly PermissionRequest[] | undefined,
): PermissionRequest | undefined {
  if (!records || call.raw_input === null || call.raw_input === undefined)
    return undefined;
  const want = canonical(call.raw_input);
  return records.find((r) => {
    if (r.matched_rule !== AUTO_APPROVE_RULE) return false;
    const raw = r.raw_input as { tool?: string; arguments?: unknown } | null;
    return (
      !!raw?.tool &&
      call.title.endsWith(raw.tool) &&
      canonical(raw.arguments) === want
    );
  });
}
