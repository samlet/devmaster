import { createCipheriv, createDecipheriv, randomBytes, scryptSync } from "node:crypto";
import { cookies } from "next/headers";

// 会话只存「你是谁 + 当前在哪个租户」，不存 access token：
// 控制台的读走服务端 BFF 签名、写走 BFF 签名，都不需要把用户令牌带在浏览器里。
// 少一个令牌就少一处泄露面。

const COOKIE_NAME = "devmaster_session";
const COOKIE_MAX_AGE = 8 * 60 * 60;

export type SessionOrganization = {
  id: string;
  code: string;
  name: string;
  status: string;
  roles: string[];
};

export type Session = {
  sub: string;
  /** token 的实际签发方；人身份键是 (issuer, sub)。 */
  issuer: string;
  name: string;
  email: string;
  /** 当前组织；多组织登录时在用户选择前为空串。 */
  organizationId: string;
  organizationCode: string;
  organizationName: string;
  /** 当前组织的角色；保留 roles 字段让既有页面少改。 */
  roles: string[];
  /** 本地登记的全部有效组织，用于切换。 */
  organizations: SessionOrganization[];
  /** 过期时间（epoch 秒）。cookie 过期与它取较早者。 */
  exp: number;
};

export type NewSessionInput = {
  sub: string;
  issuer: string;
  name: string;
  email: string;
  organization?: SessionOrganization;
  organizations: SessionOrganization[];
};

function secret(): string {
  const value = process.env.DEVMASTER_SESSION_SECRET ?? "";
  if (value.length < 32) {
    throw new Error("DEVMASTER_SESSION_SECRET must be at least 32 characters");
  }
  return value;
}

// 用 scrypt 派生固定长度密钥：secret 是人写的，长度不定，直接当 AES key 不安全。
function key(): Buffer {
  return scryptSync(secret(), "devmaster-session-v1", 32);
}

/** AES-256-GCM 封装：iv(12) + tag(16) + ciphertext。 */
export function seal(session: Session): string {
  const iv = randomBytes(12);
  const cipher = createCipheriv("aes-256-gcm", key(), iv);
  const ciphertext = Buffer.concat([cipher.update(JSON.stringify(session), "utf8"), cipher.final()]);
  return Buffer.concat([iv, cipher.getAuthTag(), ciphertext]).toString("base64url");
}

export function open(token: string): Session | null {
  try {
    const raw = Buffer.from(token, "base64url");
    if (raw.length <= 28) {
      return null;
    }
    const decipher = createDecipheriv("aes-256-gcm", key(), raw.subarray(0, 12));
    decipher.setAuthTag(raw.subarray(12, 28));
    const plaintext = Buffer.concat([decipher.update(raw.subarray(28)), decipher.final()]).toString("utf8");
    const session = JSON.parse(plaintext) as Session;
    // 旧 cookie 没有 issuer/organizations，强制重新登录，避免半新半旧的状态。
    if (!session.sub || !session.issuer || !Array.isArray(session.organizations) || session.exp * 1000 < Date.now()) {
      return null;
    }
    return session;
  } catch {
    // 密钥轮换、篡改、过期都会走到这里：一律当作未登录，不抛给页面。
    return null;
  }
}

export async function readSession(): Promise<Session | null> {
  const store = await cookies();
  const raw = store.get(COOKIE_NAME)?.value;
  return raw ? open(raw) : null;
}

export async function writeSession(session: Session): Promise<void> {
  const store = await cookies();
  store.set(COOKIE_NAME, seal(session), {
    httpOnly: true,
    sameSite: "lax",
    path: "/",
    maxAge: COOKIE_MAX_AGE,
    // 本地是 http；生产（https）应打开 secure。用环境判断而不是写死，
    // 免得本地调试时 cookie 直接被浏览器丢掉。
    secure: process.env.NODE_ENV === "production",
  });
}

export async function clearSession(): Promise<void> {
  const store = await cookies();
  store.delete(COOKIE_NAME);
}

export function newSession(input: NewSessionInput): Session {
  const org = input.organization;
  return {
    sub: input.sub,
    issuer: input.issuer,
    name: input.name,
    email: input.email,
    organizationId: org?.id ?? "",
    organizationCode: org?.code ?? "",
    organizationName: org?.name ?? "",
    roles: org?.roles ?? [],
    organizations: input.organizations,
    exp: Math.floor(Date.now() / 1000) + COOKIE_MAX_AGE,
  };
}
