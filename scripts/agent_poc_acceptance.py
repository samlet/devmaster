#!/usr/bin/env python3
"""Agent POC-1 验收：真实 service account token + claim/transition 边界 + RLS 清单。

前置：
  export DEVMASTER_ORCHARD_AGENT_TOKEN='...'   # devmaster-agent client_credentials
  export DEVMASTER_RUN_INTEGRATION=1
  export DEVMASTER_DATABASE_NAME=devmaster_test

token 获取（本地）：
  cd ../local-idp
  ./local-idp token --realm orchard --client devmaster-agent --service-account \\
    --secret "$DEVMASTER_AGENT_SECRET" --scope 'openid organization:saleshub-dev'
"""

from __future__ import annotations

import os
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def require(name: str) -> str:
    value = os.environ.get(name, "").strip()
    if not value:
        raise SystemExit(f"缺少环境变量 {name}")
    return value


def run(label: str, cmd: list[str], cwd: Path) -> None:
    print(f"== {label}")
    proc = subprocess.run(cmd, cwd=cwd, text=True, capture_output=True)
    if proc.returncode != 0:
        sys.stderr.write(proc.stdout)
        sys.stderr.write(proc.stderr)
        raise SystemExit(f"{label} FAILED ({proc.returncode})")
    print(proc.stdout.strip().splitlines()[-1] if proc.stdout.strip() else "ok")


def main() -> int:
    require("DEVMASTER_ORCHARD_AGENT_TOKEN")
    db = require("DEVMASTER_DATABASE_NAME")
    os.environ["DEVMASTER_RUN_INTEGRATION"] = "1"

    run(
        "真实 agent token 解析租户",
        ["go", "test", "./internal/platform/auth", "-run", "TestOrchardAgentTokenResolvesAgent", "-count=1"],
        ROOT / "backend",
    )
    run(
        "claim/transition 边界",
        ["go", "test", "./internal/workitem/adapter/postgres",
         "-run", "TestAgentClaimAndTransitionBoundary", "-count=1"],
        ROOT / "backend",
    )
    run(
        "RLS 清单",
        ["python3", "scripts/check_saas_tenancy_inventory.py",
         "--database-url", db, "--fail-on-known"],
        ROOT,
    )
    print("PASS: agent POC-1 acceptance")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
