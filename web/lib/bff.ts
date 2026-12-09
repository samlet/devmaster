// 服务端到后端的签名通道。
//
// 控制台的所有读写都走这里：签名密钥只在服务端，浏览器拿不到。
// P1 起签名覆盖 method/path/query/body 与 organization——租户和身份一起进签名，
// 不能再出现「身份在签名里、租户在签名外」。

import { createHash, createHmac } from "node:crypto";

import { readSession, type SessionOrganization } from "@/lib/session";

const API_URL = process.env.DEVMASTER_API_URL ?? "http://127.0.0.1:8291";

function secret(): string {
  return process.env.DEVMASTER_BFF_SECRET ?? "";
}

export function bffConfigured(): boolean {
  return secret().length > 0;
}

function sign(
  timestamp: string,
  method: string,
  path: string,
  query: string,
  body: string,
  organization: string,
): string {
  const bodyHash = createHash("sha256").update(body).digest("hex");
  const message = [timestamp, method, path, query, bodyHash, organization].join("\n");
  return createHmac("sha256", secret()).update(message).digest("hex");
}

/**
 * 调后端受签名保护的端点。
 *
 * organization 默认取当前会话；登录前（还没有会话）显式传 null/空串，
 * 后端仍会验签，只是组织为空。
 */
export async function signedFetch(
  path: string,
  init?: {
    method?: string;
    body?: string;
    /** 原始 query string，不含 ?，按调用方给的顺序签名。 */
    query?: string;
    organization?: string | null;
  },
): Promise<Response> {
  const body = init?.body ?? "";
  const method = (init?.method ?? "GET").toUpperCase();
  let pathOnly = path;
  let query = init?.query ?? "";
  // 兼容调用方把 query 直接拼在 path 里的写法；签名必须把 path 与 query 分开。
  if (!query && path.includes("?")) {
    const index = path.indexOf("?");
    pathOnly = path.slice(0, index);
    query = path.slice(index + 1);
  }
  const session = await readSession();
  const organization =
    init?.organization !== undefined ? (init.organization ?? "") : (session?.organizationId ?? "");
  const timestamp = Math.floor(Date.now() / 1000).toString();
  const requestPath = `${API_URL}${pathOnly}${query ? `?${query}` : ""}`;
  return fetch(requestPath, {
    method,
    headers: {
      "Content-Type": "application/json",
      "X-BFF-Timestamp": timestamp,
      "X-BFF-Signature": sign(timestamp, method, pathOnly, query, body, organization),
      "X-BFF-Organization": organization,
    },
    body: body || undefined,
    cache: "no-store",
  });
}

/** GET 辅助：path 可以带 query，原样进入签名。 */
export async function backendGet(pathWithQuery: string): Promise<Response> {
  const index = pathWithQuery.indexOf("?");
  const path = index >= 0 ? pathWithQuery.slice(0, index) : pathWithQuery;
  const query = index >= 0 ? pathWithQuery.slice(index + 1) : "";
  return signedFetch(path, { query });
}

/**
 * 登录/切换组织时向控制面读取 (issuer, subject) 的本地成员关系。
 * 返回的 roles 是租户内角色，不是 Keycloak realm 角色。
 */
export async function fetchTenantContext(
  issuer: string,
  subject: string,
): Promise<SessionOrganization[]> {
  const response = await signedFetch("/api/auth/context", {
    method: "POST",
    body: JSON.stringify({ issuer, subject }),
    organization: "",
  });
  if (!response.ok) {
    const detail = (await response.text()).trim();
    throw new Error(detail || `后端返回 HTTP ${response.status}`);
  }
  const payload = (await response.json()) as { organizations?: SessionOrganization[] };
  return (payload.organizations ?? []).map((item) => ({
    id: item.id,
    code: item.code,
    name: item.name,
    status: item.status,
    roles: item.roles ?? [],
  }));
}

/** 把 keycloak/<sub> 解析成主体锚点。未接入主体目录时返回 null。 */
export async function resolveAnchor(subject: string, issuer = ""): Promise<string | null> {
  if (!bffConfigured() || !subject) {
    return null;
  }
  try {
    const params: Record<string, string> = { source: "keycloak", external_id: subject };
    if (issuer) {
      params.issuer = issuer;
    }
    const query = new URLSearchParams(params).toString();
    const response = await signedFetch("/api/subjects/resolve", { query });
    if (!response.ok) {
      return null;
    }
    const payload = (await response.json()) as { found?: boolean; anchor_id?: string };
    return payload.found && payload.anchor_id ? payload.anchor_id : null;
  } catch {
    return null;
  }
}
