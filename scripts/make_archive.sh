#!/usr/bin/env bash
# Собирает zip для сдачи: файлы из git на HEAD и отчёт.
# Запуск: scripts/make_archive.sh <out.zip> <report.docx> [report.pdf]
# Вторым аргументом подходит и PDF, файл просто копируется.
set -euo pipefail
out=${1:?usage: make_archive.sh <out.zip> <report.docx> [report.pdf]}
docx=${2:?usage: make_archive.sh <out.zip> <report.docx> [report.pdf]}
pdf=${3:-}
out_abs="$(cd "$(dirname "$out")" && pwd)/$(basename "$out")"
cd "$(git rev-parse --show-toplevel)"
if [ -n "$(git status --porcelain)" ]; then
  echo "working tree is dirty: commit first, the archive is built from HEAD" >&2
  exit 1
fi
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
mkdir "$stage/go-microservice"
git archive HEAD | tar -x -C "$stage/go-microservice"
cp "$docx" "$stage/"
[ -n "$pdf" ] && cp "$pdf" "$stage/"
# В архив не должны попасть секреты, vendor и бинарники.
bad=$(cd "$stage" && find . \( -name .env -o -name vendor -o -name .git -o -name .DS_Store -o -name __MACOSX \) -print)
if [ -n "$bad" ]; then echo "forbidden entries: $bad" >&2; exit 1; fi
bins=$(find "$stage" -type f -exec file {} + | grep -E 'ELF|Mach-O' || true)
if [ -n "$bins" ]; then echo "binaries found: $bins" >&2; exit 1; fi
rm -f "$out_abs"
(cd "$stage" && zip -qrX "$out_abs" .)
echo "written: $out_abs"
