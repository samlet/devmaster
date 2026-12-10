#!/usr/bin/env sh
# 从源码安装 devmaster CLI；需要 Go 1.27+。
set -eu
VERSION="${DEVMASTER_VERSION:-latest}"
echo "安装 devmaster CLI（$VERSION）..."
go install "github.com/xiaofeiwu/devmaster/backend/cmd/devmaster@${VERSION}"
echo "已安装：$(command -v devmaster || true)"
