#!/usr/bin/env python3
"""为 devmaster agent 创建/更新 orchard service account 并加入 Organization。

用法：
  export KEYCLOAK_ADMIN_USER=devadmin
  export KEYCLOAK_ADMIN_PASSWORD=...
  python3 scripts/agent_service_account.py \\
    --client-id devmaster-agent-acme \\
    --org-alias acme

- 创建 confidential client（client_credentials），可选 scope organization，
  加 devmaster-api audience mapper。
- 把 service account user 加入目标 Keycloak Organization。
- 新 client 生成 secret 并打印一次；已存在时用 --rotate 轮换并打印新 secret。

注意：secret 只应写入密钥管理，不要提交到 Git 或写进命令历史。
"""

from __future__ import annotations

import argparse
import base64
import json
import os
import secrets
import sys
import urllib.error
import urllib.parse
import urllib.request


def request(method: str, url: str, token: str | None, body: object | None = None) -> tuple[int, object]:
    data = None
    headers = {}
    if body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = f"Bearer {token}"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=15) as response:
            raw = response.read()
            return response.status, json.loads(raw) if raw else None
    except urllib.error.HTTPError as exc:
        raw = exc.read().decode(errors="replace")
        try:
            parsed = json.loads(raw) if raw else None
        except json.JSONDecodeError:
            parsed = raw
        return exc.code, parsed


def admin_token(base: str) -> str:
    user = os.environ.get("KEYCLOAK_ADMIN_USER", "")
    password = os.environ.get("KEYCLOAK_ADMIN_PASSWORD", "")
    if not user or not password:
        raise SystemExit("需要 KEYCLOAK_ADMIN_USER / KEYCLOAK_ADMIN_PASSWORD")
    form = urllib.parse.urlencode({
        "client_id": "admin-cli",
        "username": user,
        "password": password,
        "grant_type": "password",
    }).encode()
    req = urllib.request.Request(
        f"{base}/realms/master/protocol/openid-connect/token",
        data=form,
        headers={"Content-Type": "application/x-www-form-urlencoded"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=15) as response:
        return json.loads(response.read())["access_token"]


def find_client(base: str, realm: str, token: str, client_id: str) -> dict | None:
    status, payload = request(
        "GET",
        f"{base}/admin/realms/{realm}/clients?clientId={urllib.parse.quote(client_id)}",
        token,
    )
    if status != 200 or not isinstance(payload, list):
        raise SystemExit(f"查询 client 失败: HTTP {status} {payload}")
    return payload[0] if payload else None


def ensure_client(base: str, realm: str, token: str, client_id: str, secret: str | None) -> tuple[str, str | None, bool]:
    existing = find_client(base, realm, token, client_id)
    created = False
    if existing is None:
        client_secret = secret or secrets.token_urlsafe(32)
        status, payload = request("POST", f"{base}/admin/realms/{realm}/clients", token, {
            "clientId": client_id,
            "enabled": True,
            "publicClient": False,
            "standardFlowEnabled": False,
            "directAccessGrantsEnabled": False,
            "serviceAccountsEnabled": True,
            "secret": client_secret,
            "optionalClientScopes": ["organization"],
        })
        if status not in (200, 201):
            raise SystemExit(f"创建 client 失败: HTTP {status} {payload}")
        existing = find_client(base, realm, token, client_id)
        if existing is None:
            raise SystemExit("client 创建后查不到")
        created = True
        rotate_secret = client_secret
    else:
        rotate_secret = None
        request("PUT", f"{base}/admin/realms/{realm}/clients/{existing['id']}", token, {
            **existing,
            "serviceAccountsEnabled": True,
            "standardFlowEnabled": False,
            "directAccessGrantsEnabled": False,
            "optionalClientScopes": sorted(set(existing.get("optionalClientScopes", [])) | {"organization"}),
        })

    mapper_name = "devmaster-api-audience"
    status, mappers = request(
        "GET", f"{base}/admin/realms/{realm}/clients/{existing['id']}/protocol-mappers/models", token
    )
    if status == 200 and isinstance(mappers, list) and not any(m.get("name") == mapper_name for m in mappers):
        status, payload = request(
            "POST",
            f"{base}/admin/realms/{realm}/clients/{existing['id']}/protocol-mappers/models",
            token,
            {
                "name": mapper_name,
                "protocol": "openid-connect",
                "protocolMapper": "oidc-audience-mapper",
                "config": {
                    "included.custom.audience": "devmaster-api",
                    "access.token.claim": "true",
                    "id.token.claim": "false",
                    "userinfo.token.claim": "false",
                },
            },
        )
        if status not in (200, 201):
            raise SystemExit(f"创建 audience mapper 失败: HTTP {status} {payload}")

    return existing["id"], rotate_secret, created


def rotate_client_secret(base: str, realm: str, token: str, client_uuid: str) -> str:
    status, payload = request(
        "POST", f"{base}/admin/realms/{realm}/clients/{client_uuid}/client-secret", token
    )
    if status not in (200, 201) or not isinstance(payload, dict) or not payload.get("value"):
        raise SystemExit(f"轮换 secret 失败: HTTP {status} {payload}")
    return payload["value"]


def find_org(base: str, realm: str, token: str, alias: str) -> str:
    status, payload = request("GET", f"{base}/admin/realms/{realm}/organizations", token)
    if status != 200 or not isinstance(payload, list):
        raise SystemExit(f"查询 Organization 失败: HTTP {status} {payload}")
    for org in payload:
        if org.get("alias") == alias:
            return org["id"]
    raise SystemExit(f"Organization alias={alias!r} 不存在")


def add_member(base: str, realm: str, token: str, org_id: str, user_id: str) -> None:
    # Keycloak 26 的 members 端点要求 body 是 JSON 字符串（user id），不是对象。
    status, payload = request(
        "POST",
        f"{base}/admin/realms/{realm}/organizations/{org_id}/members",
        token,
        user_id,
    )
    if status not in (200, 201, 204, 409):
        raise SystemExit(f"加入 Organization 失败: HTTP {status} {payload}")


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--base-url", default=os.environ.get("KEYCLOAK_BASE_URL", "http://localhost:8184"))
    parser.add_argument("--realm", default=os.environ.get("KEYCLOAK_REALM", "orchard"))
    parser.add_argument("--client-id", required=True)
    parser.add_argument("--org-alias", required=True)
    parser.add_argument("--secret", default=None, help="新建 client 时使用的 secret；空则随机生成")
    parser.add_argument("--rotate", action="store_true", help="已存在的 client 轮换 secret")
    args = parser.parse_args()

    base = args.base_url.rstrip("/")
    token = admin_token(base)
    client_uuid, new_secret, created = ensure_client(base, args.realm, token, args.client_id, args.secret)
    if args.rotate and not created:
        new_secret = rotate_client_secret(base, args.realm, token, client_uuid)

    status, user = request(
        "GET", f"{base}/admin/realms/{args.realm}/clients/{client_uuid}/service-account-user", token
    )
    if status != 200 or not isinstance(user, dict) or not user.get("id"):
        raise SystemExit(f"读取 service account user 失败: HTTP {status} {user}")
    org_id = find_org(base, args.realm, token, args.org_alias)
    add_member(base, args.realm, token, org_id, user["id"])

    print(f"client_id={args.client_id}")
    print(f"client_uuid={client_uuid}")
    print(f"service_account_subject={user['id']}")
    print(f"organization_alias={args.org_alias}")
    print(f"organization_id={org_id}")
    if new_secret:
        print(f"client_secret={new_secret}  # 只打印一次，立即写入密钥管理")
    else:
        print("client_secret=<unchanged；轮换请加 --rotate>")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
