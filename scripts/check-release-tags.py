#!/usr/bin/env python3
"""发布前镜像 tag 一致性检查。

背景：egress-install.*.yaml 里的 api-server 镜像不是给 api-server 本体用的，而是给
出网代理里的 egress-sync 容器用的（egress-sync 二进制打包在 api-server 镜像里）。
只有 egress-sync 自身变化时才需要升这个 tag；忘了升会让代理悄悄跑旧版 egress-sync。

用法：
    python scripts/check-release-tags.py --base <上一版发布对应的 git 提交或分支>

检查项：
    1. deploy/install.yaml 的 operator tag 必须等于 config/manager/kustomization.yaml 的 newTag。
    2. 若 <base> 以来改动了 cmd/egress-sync、internal/egress 或 Dockerfile.api-server，
       则 egress-install.*.yaml 里所有 api-server tag 必须等于 deploy/api-server-deploy.yaml 的 tag。
"""
import argparse
import os
import re
import subprocess
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

OPERATOR_IMAGE = "deploy/install.yaml"
OPERATOR_KUSTOMIZATION = "config/manager/kustomization.yaml"
API_SERVER_IMAGE = "deploy/api-server-deploy.yaml"
EGRESS_INSTALLS = [
    "deploy/production-egress/egress-install.old.yaml",
    "deploy/production-egress/egress-install.new.yaml",
    "deploy/production-egress/egress-install.production.yaml",
]
EGRESS_SYNC_PATHS = ("cmd/egress-sync/", "internal/egress/", "Dockerfile.api-server")


def read(rel):
    with open(os.path.join(ROOT, rel), encoding="utf-8") as f:
        return f.read().replace("\r", "")


def tags(rel, image):
    return sorted(set(re.findall(r"^\s*image:\s*%s:([^\s#]+)" % re.escape(image), read(rel), re.M)))


def changed_since(base):
    out = subprocess.run(["git", "diff", "--name-only", base], cwd=ROOT,
                         capture_output=True, text=True, encoding="utf-8")
    if out.returncode != 0:
        sys.exit("无法执行 git diff %s：\n%s" % (base, out.stderr.strip()))
    return [l.strip() for l in out.stdout.splitlines() if l.strip()]


def main():
    if not sys.stdout.isatty():
        sys.stdout.reconfigure(encoding="utf-8")
    p = argparse.ArgumentParser(description="发布前镜像 tag 一致性检查")
    p.add_argument("--base", default="origin/main", help="上一版发布对应的 git 提交/分支（默认 origin/main）")
    args = p.parse_args()
    failed = False

    install = tags(OPERATOR_IMAGE, "workspace-operator")
    kust = re.findall(r"^\s*newTag:\s*(\S+)", read(OPERATOR_KUSTOMIZATION), re.M)
    if len(install) == 1 and len(kust) == 1 and install[0] == kust[0]:
        print("[OK]   install.yaml operator tag == kustomization newTag (%s)" % install[0])
    else:
        failed = True
        print("[FAIL] install.yaml operator tag %s != kustomization newTag %s（用 kustomize 重新生成 install.yaml）" % (install, kust))

    changed = changed_since(args.base)
    touched = sorted({c for c in changed if c.startswith(EGRESS_SYNC_PATHS)})
    api = tags(API_SERVER_IMAGE, "api-server")
    installs = {rel: tags(rel, "api-server") for rel in EGRESS_INSTALLS}
    if touched:
        print("[INFO] %s 以来 egress-sync 相关文件有改动（%d 个），egress-install 的 api-server tag 必须同步：" % (args.base, len(touched)))
        for c in touched[:10]:
            print("       - %s" % c)
        if len(touched) > 10:
            print("       - ...")
        for rel, t in installs.items():
            if t != api:
                failed = True
                print("[FAIL] %s 的 api-server tag %s != api-server-deploy.yaml 的 %s" % (rel, t, api))
        if not failed:
            print("[OK]   所有 egress-install.*.yaml 的 api-server tag 均为 %s" % api[0])
    else:
        print("[INFO] %s 以来未改动 egress-sync（%s），egress-install 的 api-server tag 无需同步（当前 %s）"
              % (args.base, ", ".join(EGRESS_SYNC_PATHS), sorted({t for v in installs.values() for t in v})))

    if failed:
        sys.exit(1)
    print("检查通过")


if __name__ == "__main__":
    main()
