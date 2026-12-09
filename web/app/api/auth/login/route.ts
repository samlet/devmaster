import { redirect } from "next/navigation";
import { cookies } from "next/headers";

import {
  AUTH_MODE,
  DEV_ACCOUNTS,
  DEV_DEFAULT_SUBJECT,
  OIDC_CLIENT_ID,
  OIDC_REDIRECT_URI,
  OIDC_SCOPES,
  authorizationEndpoint,
  codeChallenge,
  quickLoginAvailable,
  randomToken,
} from "@/lib/oidc";
import { newSession, writeSession, type SessionOrganization } from "@/lib/session";

export const dynamic = "force-dynamic";

const STATE_COOKIE = "devmaster_oidc_state";
const VERIFIER_COOKIE = "devmaster_oidc_verifier";

export async function GET(request: Request) {
  const url = new URL(request.url);

  // 快速登录：点一下就给会话，不跳 Keycloak。仅非生产环境可用。
  // 账号的 sub 与 realm 里的用户 id 一致，所以和真实登录是同一个主体。
  if (quickLoginAvailable()) {
    const quick = (url.searchParams.get("quick") ?? "").trim();
    if (quick) {
      const account = DEV_ACCOUNTS.find((item) => item.sub === quick);
      if (!account) {
        redirect(`/login?error=${encodeURIComponent("未知的快速登录账号")}`);
      }
      const organization: SessionOrganization = {
        id: "00000000-0000-0000-0000-000000000001",
        code: "devmaster-local",
        name: "Devmaster Local",
        status: "ACTIVE",
        roles: [...account.roles],
      };
      await writeSession(newSession({
        sub: account.sub,
        issuer: "quick",
        name: account.name,
        email: "",
        organization,
        organizations: [organization],
      }));
      redirect("/");
    }
  }

  // dev 模式：本地没有 IdP 时给一个固定身份，方便把界面跑起来。
  // 它只在显式设置 DEVMASTER_AUTH_MODE=dev 时生效，默认走 oidc。
  if (AUTH_MODE === "dev") {
    const subject = (url.searchParams.get("subject") ?? DEV_DEFAULT_SUBJECT).trim() || DEV_DEFAULT_SUBJECT;
    const organization: SessionOrganization = {
      id: "00000000-0000-0000-0000-000000000001",
      code: "devmaster-local",
      name: "Devmaster Local",
      status: "ACTIVE",
      roles: ["DEV_ADMIN"],
    };
    await writeSession(newSession({
      sub: subject,
      issuer: "dev",
      name: subject,
      email: "",
      organization,
      organizations: [organization],
    }));
    redirect("/");
  }

  const state = randomToken(24);
  const verifier = randomToken(48);
  const store = await cookies();
  store.set(STATE_COOKIE, state, { httpOnly: true, sameSite: "lax", path: "/", maxAge: 600 });
  store.set(VERIFIER_COOKIE, verifier, { httpOnly: true, sameSite: "lax", path: "/", maxAge: 600 });

  const authorize = new URL(authorizationEndpoint);
  authorize.searchParams.set("client_id", OIDC_CLIENT_ID);
  authorize.searchParams.set("response_type", "code");
  authorize.searchParams.set("scope", OIDC_SCOPES);
  authorize.searchParams.set("redirect_uri", OIDC_REDIRECT_URI);
  authorize.searchParams.set("state", state);
  authorize.searchParams.set("code_challenge", codeChallenge(verifier));
  authorize.searchParams.set("code_challenge_method", "S256");
  redirect(authorize.toString());
}
