import { redirect } from "next/navigation";

import { readSession } from "@/lib/session";

export const dynamic = "force-dynamic";

export default async function SelectOrganizationPage({
  searchParams,
}: {
  searchParams: Promise<{ error?: string }>;
}) {
  const session = await readSession();
  if (!session) {
    redirect("/login");
  }
  if (session.organizationId) {
    redirect("/");
  }
  if (session.organizations.length === 0) {
    redirect("/login?error=没有可用组织，请联系管理员");
  }
  const params = await searchParams;

  return (
    <main>
      <header className="page">
        <h1>选择组织</h1>
        <span className="hint">{session.name}</span>
      </header>

      {params.error ? <p className="error">切换失败：{params.error}</p> : null}

      <div className="card login-card">
        <p className="hint">
          你属于多个组织。请选择本次会话使用的租户；切换组织会重新校验本地成员关系与角色。
        </p>
        <div className="quick-login">
          {session.organizations.map((organization) => (
            <form key={organization.id} action="/api/auth/select-org" method="post">
              <input type="hidden" name="code" value={organization.code} />
              <button type="submit" className="button-link">
                {organization.name}（{organization.code}）
              </button>
            </form>
          ))}
        </div>
      </div>

      <footer className="page">
        <span>组织角色由 devmaster 成员表决定，Keycloak 只负责证明你的身份。</span>
      </footer>
    </main>
  );
}
