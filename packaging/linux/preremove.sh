#!/bin/sh
# deb: remove; rpm: 0 — удаление совсем. При обновлении службу не выключаем
if [ "$1" = "remove" ] || [ "$1" = "0" ]; then
  if [ -d /run/systemd/system ]; then
    systemctl disable --now aristocrat-media.service || true
  fi
fi
exit 0
