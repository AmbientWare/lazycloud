package images

func dockerInstall() []string {
	const distribution = `set -eu; . /etc/os-release; ` +
		`case "$ID" in debian|ubuntu) ;; ` +
		`*) echo "Docker installation supports only Debian and Ubuntu base images; got $ID" ` +
		`>&2; exit 64 ;; esac; `
	return []string{
		`apt-get update && DEBIAN_FRONTEND=noninteractive ` +
			`apt-get install -y ca-certificates curl gnupg`,
		distribution +
			`install -m 0755 -d /etc/apt/keyrings; ` +
			`curl -fsSL "https://download.docker.com/linux/$ID/gpg" ` +
			`| gpg --dearmor --yes -o /etc/apt/keyrings/docker.gpg; ` +
			`chmod a+r /etc/apt/keyrings/docker.gpg`,
		distribution +
			`test -n "${VERSION_CODENAME:-}" || ` +
			`(echo "Docker installation requires VERSION_CODENAME in /etc/os-release" ` +
			`>&2; exit 64); ` +
			`printf 'deb [arch=%s signed-by=/etc/apt/keyrings/docker.gpg] %s %s stable\n' ` +
			`"$(dpkg --print-architecture)" "https://download.docker.com/linux/$ID" ` +
			`"$VERSION_CODENAME" > /etc/apt/sources.list.d/docker.list`,
		`apt-get update && apt-get install -y docker-ce docker-ce-cli containerd.io ` +
			`docker-buildx-plugin docker-compose-plugin iptables`,
		`test -x /usr/local/bin/docker-compose || ` +
			`ln -sf /usr/libexec/docker/cli-plugins/docker-compose ` +
			`/usr/local/bin/docker-compose`,
		// A sandboxed container has only the legacy tables.
		`update-alternatives --set iptables /usr/sbin/iptables-legacy && ` +
			`update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy`,
		`docker --version && docker compose version`,
		`apt-get clean && rm -rf /var/lib/apt/lists/*`,
	}
}
