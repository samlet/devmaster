import { redirect } from "next/navigation";

import { fetchTenantContext } from "@/lib/bff";
import { newSession, readSession, writeSession } from "@/lib/session";

export const dynamic = "force-dynamic";

export async function POST(request: Request) {
  const form = await request.formData();
  const code = String(form.get("code") ?? "").trim();

  const session = await readSession();
  if (!session) {
    redirect("/login");
  }
  if (!code) {
    redirect("/select-org?error=缺少组织 code");
  }

  // 不信任 session 里缓存的角色：切换时重新向控制面核对成员关系。
  let organizations;
  try {
    organizations = await fetchTenantContext(session!.issuer, session!.sub);
  } catch (cause) {
    const message = cause instanceof Error ? cause.message : "读取租户成员关系失败";
    redirect(`/select-org?error=${encodeURIComponent(message)}`);
  }
  const organization = organizations.find((item) => item.code === code);
  if (!organization) {
    redirect(`/select-org?error=${encodeURIComponent("你不是该组织的有效成员")}`);
  }

  await writeSession(newSession({
    sub: session!.sub,
    issuer: session!.issuer,
    name: session!.name,
    email: session!.email,
    organization,
    organizations,
  }));
  redirect("/");
}
