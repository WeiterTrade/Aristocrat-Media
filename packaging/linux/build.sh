#!/bin/bash
# Собирает три пакета из dist/ в out/:  build.sh <версия>
set -e
export VERSION="$1" RELEASE=1
N="${NFPM:-nfpm}"
mkdir -p out
chmod 755 dist/aristocrat-media dist/ffmpeg dist/ffprobe
"$N" package -f packaging/linux/nfpm.yaml -p deb -t "out/aristocrat-media_${VERSION}_amd64.deb"
"$N" package -f packaging/linux/nfpm.yaml -p rpm -t "out/aristocrat-media-${VERSION}.x86_64.rpm"
# Российские ОС: сжатие gzip понимает любой rpm, даже старый apt-rpm в ALT
sed "s/compression: xz/compression: gzip/" packaging/linux/nfpm.yaml > /tmp/nfpm-ru.yaml
RELEASE=alt1 "$N" package -f /tmp/nfpm-ru.yaml -p rpm -t "out/aristocrat-media-${VERSION}-ALT-RedOS.x86_64.rpm"
