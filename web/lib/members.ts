import { backendGet } from "./bff";

export type Member = {
  issuer: string;
  subject: string;
  principal_type: string;
  roles: string[];
  status: string;
};

export async function listMembers(): Promise<Member[]> {
  try {
    const response = await backendGet("/api/members");
    if (!response.ok) return [];
    const payload = (await response.json()) as { members?: Member[] };
    return (payload.members ?? []).filter((member) => member.status === "ACTIVE");
  } catch {
    return [];
  }
}

export function memberValue(member: Member): string {
  return `${member.issuer}|${member.subject}`;
}

export function memberLabel(member: Member): string {
  const kind = member.principal_type === "AGENT" ? "agent" : "人";
  return `${kind} · ${member.subject} @ ${member.issuer}`;
}
