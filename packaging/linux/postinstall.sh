#!/bin/sh
U=aristocrat-media
if ! getent passwd $U >/dev/null 2>&1; then
  getent group $U >/dev/null 2>&1 || groupadd -r $U || true
  S=/sbin/nologin; [ -x /usr/sbin/nologin ] && S=/usr/sbin/nologin
  useradd -r -g $U -d /var/lib/$U -M -s $S $U || true
fi
mkdir -p /var/lib/$U && chown $U:$U /var/lib/$U && chmod 750 /var/lib/$U || true
if [ -d /run/systemd/system ]; then
  systemctl daemon-reload || true
  systemctl enable $U.service || true
  systemctl restart $U.service || true
fi
if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
  firewall-cmd --quiet --permanent --add-port=8097/tcp || true
  firewall-cmd --quiet --add-port=8097/tcp || true
fi
exit 0
