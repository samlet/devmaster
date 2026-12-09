import { cookies } from "next/headers";
import { redirect } from "next/navigation";

import {
  OIDC_CLIENT_ID,
  OIDC_ISSUER,
  OIDC_REDIRECT_URI,
  decodeIdToken,
  tokenEndpoint,
  type TokenResponse,
} from "@/lib/oidc";
import { fetchTenantContext } from "@/lib/bff";
import { newSession, writeSession } from "@/lib/session";

export const dynamic = "force-dynamic";

const STATE_COOKIE = "devmaster_oidc_state";
const VERIFIER_COOKIE = "devmaster_oidc_verifier";

function fail(reason: string): never {
  redirect(`/login?error=${encodeURIComponent(reason)}`);
}

export async function GET(request: Request) {
  const url = new URL(request.url);
  const code = url.searchParams.get("code");
  const state = url.searchParams.get("state");
  const error = url.searchParams.get("error");

  if (error) {
    fail(url.searchParams.get("error_description") ?? error);
  }
  if (!code) {
    fail("回调缺少 code");
  }

  const store = await cookies();
  const expectedState = store.get(STATE_COOKIE)?.value;
  const verifier = store.get(VERIFIER_COOKIE)?.value;
  // state 一次性使用：无论成败都清掉，避免重放。
  store.delete(STATE_COOKIE);
  store.delete(VERIFIER_COOKIE);

  if (!expectedState || !state || expectedState !== state) {
    fail("state 不匹配，请重新登录");
  }
  if (!verifier) {
    fail("缺少 PKCE verifier，请重新登录");
  }

  let tokens: TokenResponse;
  try {
    const response = await fetch(tokenEndpoint, {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({
        grant_type: "authorization_code",
        code: code as string,
        redirect_uri: OIDC_REDIRECT_URI,
        client_id: OIDC_CLIENT_ID,
        code_verifier: verifier as string,
      }),
      cache: "no-store",
    });
    tokens = (await response.json()) as TokenResponse;
    if (!response.ok || !tokens.id_token) {
      fail(tokens.error_description ?? tokens.error ?? `token 端点返回 ${response.status}`);
    }
  } catch (cause) {
    fail(cause instanceof Error ? cause.message : "换取令牌失败");
  }

  let claims;
  try {
    claims = decodeIdToken(tokens!.id_token as string);
  } catch (cause) {
    fail(cause instanceof Error ? cause.message : "id_token 无效");
  }

  const sub = claims.sub as string;
  const issuer = claims.iss ?? OIDC_ISSUER;
  const name = claims.name ?? claims.preferred_username ?? sub;

  // 先查本地成员关系，再决定会话属于哪个组织。
  // Keycloak 的 org claim 只说明"IdP 认为他在这个组织"；本地成员表才是授权依据。
  let organizations;
  try {
    organizations = await fetchTenantContext(issuer, sub);
  } catch (cause) {
    fail(cause instanceof Error ? cause.message : "读取租户成员关系失败");
  }
  if (organizations.length === 0) {
    fail("你还没有加入任何 devmaster 租户，请联系管理员开户");
  }
  if (organizations.length > 1) {
    // 多组织：先写一个没有当前组织的会话，选完再定。
    await writeSession(newSession({
      sub,
      issuer,
      name,
      email: claims.email ?? "",
      organizations,
    }));
    redirect("/select-org");
  }

  const organization = organizations[0];
  await writeSession(newSession({
    sub,
    issuer,
    name,
    email: claims.email ?? "",
    organization,
    organizations,
  }));
  redirect("/");
}
