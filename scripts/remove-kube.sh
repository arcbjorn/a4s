#!/bin/bash
# Takes away everything install-kube.sh put on a host: the Kubernetes API with all of its
# objects, and the apps that came from there. The volumes of those apps stay.
set -uo pipefail
[ "$(id -u)" = 0 ] || { echo "run it as root" >&2; exit 1; }
[ -d /etc/a4s-kube ] || { echo "nothing here is from install-kube.sh" >&2; exit 1; }
[ "${1:-}" = --yes ] || { echo "this ends all apps that came from Kubernetes; run it with --yes" >&2; exit 1; }
systemctl disable --now a4s-kube a4s-kube-controller-manager
api=$(sed -n 's/.*--api \([^ ]*\).*/\1/p' /etc/systemd/system/a4s-server.service | head -1)
/opt/a4s/bin/a4s-kube --take-away --server "http://$api" --operator-key /etc/a4s-kube/operator || exit 1
systemctl disable --now a4s-kube-apiserver a4s-kine
rm -f /etc/systemd/system/a4s-kine.service /etc/systemd/system/a4s-kube.slice \
	/etc/systemd/system/a4s-kube{,-apiserver,-controller-manager}.service /etc/a4s-server/operators/kube.pub
systemctl daemon-reload
rm -rf --one-file-system /etc/a4s-kube /var/lib/a4s-kube /etc/a4s/host-ports
rm -f /opt/a4s/bin/{kube-apiserver,kube-controller-manager,kubectl,kine,a4s-kube}
userdel a4s-kube 2>/dev/null
echo "the Kubernetes API is gone from $(hostname)"
