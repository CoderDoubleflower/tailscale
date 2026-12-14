#!/usr/bin/env bash
# SPDX-License-Identifier: BSD-3-Clause
# Publish complete, checksum-verified assets. Existing releases are never replaced.
set -euo pipefail

tag=${1:?Usage: publish.sh TAG ASSET_DIRECTORY}
assets=${2:?Missing asset directory}
[[ "$tag" =~ ^mytailscale-v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]
[[ "${GITHUB_EVENT_NAME:?}" == push ]]
[[ "${GITHUB_REF:?}" == "refs/tags/$tag" || "$GITHUB_REF" == refs/heads/main ]]
repository=${GITHUB_REPOSITORY:?}
commit=${GITHUB_SHA:?}
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
assets=$(cd "$assets" && pwd)
[[ "$(git -C "$repo" rev-parse HEAD)" == "$commit" ]]
if [[ "$GITHUB_REF" == refs/heads/main ]]; then
  [[ "$(<"$repo/release/community/version.txt")" == "${tag#mytailscale-v}" ]]
fi

verify_tag() {
  [[ "$(gh api "repos/$repository/commits/refs/tags/$tag" --jq '.sha')" == "$commit" ]] || {
    echo 'The release tag no longer identifies the built source commit.' >&2
    exit 1
  }
}
existing=$(gh api --paginate "repos/$repository/releases?per_page=100" --jq ".[] | select(.tag_name == \"$tag\") | .id")
[[ -z "$existing" ]] || { echo "A release already exists for $tag; no assets were changed." >&2; exit 1; }

cd "$assets"
for platform in windows-amd64 linux-amd64 linux-arm64; do
  sha256sum --check --strict "SHA256SUMS-$platform"
  grep -Fx "Community bundle: $tag" "BUILD-INFO-$platform.txt"
done
for arch in amd64 arm64; do
  grep -Fx "Source commit: $commit" "BUILD-INFO-linux-$arch.txt"
done
grep -Fx 'Source commit: fb719a2a48c2ad907d32c413a403a13543d0f3ee' BUILD-INFO-windows-amd64.txt
printf '%s  %s\n' \
  413c9e4622853e64c1cd092d20c0a46c2ece6f3673658a11d32ce6ce63f893b0 tailscale.exe \
  85a43c420c5c2d74881127ef08facc61e7f96a7ce942fb82f4a3f208376d22db tailscaled.exe | sha256sum --check --strict

{
  printf 'Release: %s\nRelease commit: %s\nWorkflow: https://github.com/%s/actions/runs/%s\n\n' \
    "$tag" "$commit" "$repository" "${GITHUB_RUN_ID:?}"
  for platform in windows-amd64 linux-amd64 linux-arm64; do
    cat "BUILD-INFO-$platform.txt"
    printf '\n'
  done
} > BUILD-INFO.txt
cp "$repo/README.md" README.md
cp "$repo/LICENSE" LICENSE
files=(
  tailscale.exe tailscaled.exe
  "$tag-windows-amd64.zip" "$tag-linux-amd64.tar.gz" "$tag-linux-arm64.tar.gz"
  THIRD-PARTY-LICENSES-windows-amd64.zip BUILD-INFO.txt README.md LICENSE
)
sha256sum "${files[@]}" > SHA256SUMS
files+=(SHA256SUMS)
sha256sum --check --strict SHA256SUMS

# A version-file push may create a new lightweight tag, but only after all
# release inputs are verified. Never move or replace an existing tag.
if [[ "$GITHUB_REF" == refs/heads/main ]]; then
  matching_ref=$(gh api "repos/$repository/git/matching-refs/tags/$tag" \
    --jq ".[] | select(.ref == \"refs/tags/$tag\") | .ref")
  if [[ -z "$matching_ref" ]]; then
    gh api --method POST "repos/$repository/git/refs" \
      -f "ref=refs/tags/$tag" -f "sha=$commit" --silent
  fi
fi
verify_tag

notes="$assets/release-notes.md"
cat > "$notes" <<EOF
## myTailscale ${tag#mytailscale-v}

为 Tailscale 增加上游 SOCKS5 支持，包括控制连接、DERP 中继，以及支持 UDP ASSOCIATE 的代理上的 IPv4 数据传输。

- **Windows x64**：\`tailscale.exe\`、\`tailscaled.exe\` 是 2026-12-01 已交付文件的原件，SHA-256 完全一致；也提供 ZIP。先安装官方 Tailscale，再替换两个 exe，保留官方托盘。
- **Linux**：提供 \`amd64\` 和 \`arm64\` 静态二进制包，内含 \`tailscale\`、\`tailscaled\`、systemd 服务和安装说明。
- **代理配置**：Windows 编辑 \`%ProgramData%\\Tailscale\\tailscaled-env.txt\`；Linux 配置 \`tailscaled\` 的 systemd 环境变量。设置 \`TS_UPSTREAM_SOCKS5=127.0.0.1:1080\` 后重启服务。
- 功能、代理配置和使用步骤见 [README](https://github.com/$repository/blob/$tag/README.md)；Linux 安装见 [安装说明](https://github.com/$repository/blob/$tag/docs/linux-install.md)。
- 完整构建来源和测试范围见 \`BUILD-INFO.txt\`，下载后可用 \`SHA256SUMS\` 核验文件。

Linux 源码：\`$commit\`。Windows 原件源码：\`fb719a2a48c2ad907d32c413a403a13543d0f3ee\`。
EOF

# If upload or verification fails, the incomplete release remains a draft.
gh release create "$tag" --repo "$repository" --verify-tag --draft --prerelease --latest=false \
  --title "myTailscale ${tag#mytailscale-v} — Windows & Linux" --notes-file "$notes"
gh release upload "$tag" "${files[@]}" --repo "$repository"
release_id=$(gh api --paginate "repos/$repository/releases?per_page=100" --jq ".[] | select(.tag_name == \"$tag\") | .id")
[[ "$release_id" =~ ^[0-9]+$ ]]
gh api --paginate --slurp "repos/$repository/releases/$release_id/assets?per_page=100" > uploaded-assets.json
python3 - uploaded-assets.json "${files[@]}" <<'PY'
import hashlib
import json
import pathlib
import sys

pages = json.loads(pathlib.Path(sys.argv[1]).read_text())
remote = {a['name']: a for page in pages for a in page}
expected = sys.argv[2:]
if set(remote) != set(expected):
    raise SystemExit('Uploaded asset names differ from the verified release manifest')
for name in expected:
    path = pathlib.Path(name)
    actual = remote[name]
    with path.open('rb') as stream:
        digest = 'sha256:' + hashlib.file_digest(stream, 'sha256').hexdigest()
    if actual['state'] != 'uploaded' or actual['size'] != path.stat().st_size or actual.get('digest') != digest:
        raise SystemExit(f'Uploaded asset verification failed: {name}')
print(f'Verified all {len(expected)} uploaded assets, including their server-side SHA-256 digests.')
PY
verify_tag
gh release edit "$tag" --repo "$repository" --draft=false --prerelease --latest=false
gh release view "$tag" --repo "$repository" --json url,isDraft,assets
