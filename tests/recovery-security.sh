#!/bin/sh
set -eu

root=$(pwd)
work=$(mktemp -d)
trap 'rm -rf "${work}"' EXIT
mkdir -p "${work}/bin" "${work}/state" "${work}/lib" "${work}/proc/123" "${work}/proc/124"
export TEST_WORK="${work}"
export UDM_IPTV_STATE_DIR="${work}/state"
export PATH="${work}/bin:${PATH}"
unset UDM_IPTV_SOURCE_ONLY UDM_IPTV_PR UDM_IPTV_PACKAGE UDM_IPTV_SHA256
unset UDM_IPTV_RUN UDM_IPTV_TOKEN GITHUB_TOKEN
unset GH_TOKEN TEST_GH_VERSION TEST_GH_REJECT
export UDM_IPTV_REPOSITORY=kjanat/udm-iptv UDM_IPTV_VERSION=4.3.2
printf 'test package\n' >"${work}/package.deb"
printf 'test archive\n' >"${work}/artifact.zip"
package_sha=$(sha256sum "${work}/package.deb" | cut -d ' ' -f 1)
archive_sha=$(sha256sum "${work}/artifact.zip" | cut -d ' ' -f 1)
export TEST_PACKAGE_SHA="${package_sha}" TEST_ARCHIVE_SHA="${archive_sha}"
export UDM_IPTV_SERVICE_START_TIMEOUT_SECONDS=3 UDM_IPTV_SERVICE_STABILITY_SECONDS=6
printf 'saved answers\n' >"${work}/state/debconf.preseed"

# Redirect installed files and process records without changing the verifier.
sed "s|/usr/lib/udm-iptv/|${work}/lib/|g" \
	"${root}/udm-iptv-restore" >"${work}/udm-iptv-restore"
sed "s|/proc/|${work}/proc/|g" "${root}/install.sh" >"${work}/lib/install.sh"

cat >"${work}/bin/systemctl" <<'EOF'
#!/bin/sh
case "$1" in
	is-active)
		[ -e "${TEST_WORK}/installed" ] || exit 3
		if [ -e "${TEST_WORK}/observed" ] && [ "${TEST_HEALTH_FAILURE:-}" = inactive ]; then
			echo inactive
			exit 3
		fi
		echo active
		;;
	is-enabled) echo "${TEST_UNIT_ENABLED:-enabled}" ;;
	show)
		case "$4" in
			MainPID)
				if [ -e "${TEST_WORK}/observed" ] && [ "${TEST_HEALTH_FAILURE:-}" = pid ]; then
					echo 124
				else
					echo 123
				fi
				;;
			NRestarts)
				if [ -e "${TEST_WORK}/observed" ] && [ "${TEST_HEALTH_FAILURE:-}" = restart ]; then
					echo 1
				else
					echo 0
				fi
				;;
			*) exit 1 ;;
		esac
		;;
	enable | start | restart) echo "$*" >>"${TEST_WORK}/activation" ;;
	status) echo diagnostics >"${TEST_WORK}/diagnostics" ;;
	*) exit 1 ;;
esac
EOF
cat >"${work}/bin/sleep" <<'EOF'
#!/bin/sh
echo "$1" >>"${TEST_WORK}/sleeps"
case "$1" in
	1)
		waited=$(cat "${TEST_WORK}/waited" 2>/dev/null || echo 0)
		waited=$((waited + 1))
		echo "${waited}" >"${TEST_WORK}/waited"
		if [ "${TEST_PROXY_DELAY:-0}" -gt 0 ] && [ "${waited}" -ge "${TEST_PROXY_DELAY}" ]; then
			printf '%s\000' /usr/bin/improxy >"${TEST_WORK}/proc/123/cmdline"
		fi
		;;
	6)
		touch "${TEST_WORK}/observed"
		if [ "${TEST_HEALTH_FAILURE:-}" = process ]; then
			printf '%s\000' /usr/bin/igmpproxy >"${TEST_WORK}/proc/123/cmdline"
		fi
		;;
esac
EOF
cat >"${work}/bin/udm-iptv" <<'EOF'
#!/bin/sh
[ "$1" = diagnose ] || exit 1
echo diagnostics >"${TEST_WORK}/diagnostics"
EOF
cat >"${work}/bin/stat" <<'EOF'
#!/bin/sh
case "$2" in
	%u:%a) echo "${TEST_STATE_PERMISSIONS:-0:700}" ;;
	%d:%i) echo "${TEST_LOCK_ID:-0:0}" ;;
	%u) echo 0 ;;
	%a) echo 700 ;;
	*) exit 1 ;;
esac
EOF
cat >"${work}/bin/apt-get" <<'EOF'
#!/bin/sh
echo "$*" >>"${TEST_WORK}/apt"
touch "${TEST_WORK}/installed"
EOF
cat >"${work}/bin/chown" <<'EOF'
#!/bin/sh
exit 0
EOF
cat >"${work}/bin/install" <<'EOF'
#!/bin/sh
set -eu
test "$#" = 8
test "$1:$2:$3:$4:$5:$6:$7" = '-d:-m:700:-o:root:-g:root'
mkdir -p "$8"
chmod 700 "$8"
EOF
cat >"${work}/bin/dpkg-query" <<'EOF'
#!/bin/sh
exit 1
EOF
cat >"${work}/bin/dpkg-deb" <<'EOF'
#!/bin/sh
echo inspected >"${TEST_WORK}/inspected"
# Stop at the verification boundary, before any real installation.
exit 88
EOF
cat >"${work}/bin/curl" <<'EOF'
#!/bin/sh
echo "$*" >>"${TEST_WORK}/network"
output=
while [ "$#" -gt 0 ]; do
	case "$1" in
		-o) output=$2; shift 2 ;;
		*) url=$1; shift ;;
	esac
done
if [ -n "${output}" ]; then
	case "${url}" in
		*archive*) cp "${TEST_WORK}/artifact.zip" "${output}" ;;
		*) cp "${TEST_WORK}/package.deb" "${output}" ;;
	esac
else
	case "${url}" in
		*/releases/tags/*)
			printf '{"assets":[{"name":"udm-iptv.deb","uploader":{"name":"builder"},"digest":"%s"}]}\n' \
				"${TEST_RELEASE_DIGEST-sha256:${TEST_PACKAGE_SHA}}"
			;;
		*/artifacts*)
			printf '{\n"archive_download_url":"https://example.invalid/archive",\n"expired":false,\n"digest":"%s"\n}\n' \
				"${TEST_ARTIFACT_DIGEST-sha256:${TEST_ARCHIVE_SHA}}"
			;;
		*/actions/runs/*) printf '{"status":"completed","conclusion":"success"}\n' ;;
		*) exit 1 ;;
	esac
fi
EOF
cat >"${work}/bin/busybox" <<'EOF'
#!/bin/sh
[ "$1" = unzip ] || exit 1
echo extracted >"${TEST_WORK}/extracted"
while [ "$#" -gt 0 ]; do
	if [ "$1" = -d ]; then
		mkdir "$2/package"
		cp "${TEST_WORK}/package.deb" "$2/package/test.deb"
		exit 0
	fi
	shift
done
exit 1
EOF
cat >"${work}/bin/gh" <<'EOF'
#!/bin/sh
if [ "$1" = --version ]; then
	echo "gh version ${TEST_GH_VERSION-2.102.0} (test)"
	exit 0
fi
[ "$1" = attestation ] && [ "$2" = verify ] || exit 1
shift 2
test -f "$1"
shift
printf '%s\n' "$@" >"${TEST_WORK}/attestation"
expected='--hostname
github.com
--repo
kjanat/udm-iptv
--cert-identity
https://github.com/kjanat/udm-iptv/.github/workflows/release.yml@refs/tags/v4.3.2
--source-ref
refs/tags/v4.3.2
--cert-oidc-issuer
https://token.actions.githubusercontent.com
--predicate-type
https://slsa.dev/provenance/v1
--deny-self-hosted-runners'
test "$(cat "${TEST_WORK}/attestation")" = "${expected}" || exit 1
[ "${GH_HOST}" = github.com ] || exit 1
[ "${TEST_GH_REJECT:-0}" = 0 ]
EOF
chmod +x "${work}"/bin/*

reset_calls() {
	rm -f "${work}/apt" "${work}/installed" "${work}/activation" \
		"${work}/network" "${work}/inspected" "${work}/extracted" "${work}/attestation" \
		"${work}/observed" "${work}/waited" "${work}/sleeps" "${work}/diagnostics"
	printf '%s\000' /usr/bin/improxy >"${work}/proc/123/cmdline"
	printf '%s\000' /usr/bin/improxy >"${work}/proc/124/cmdline"
	if [ "${TEST_PROXY_DELAY:-0}" -gt 0 ] || [ "${TEST_HEALTH_FAILURE:-}" = missing ]; then
		printf '%s\000' /bin/sh /usr/lib/udm-iptv/udm-iptvd start >"${work}/proc/123/cmdline"
	fi
}

check_readiness() {
	want=$1
	reset_calls
	touch "${work}/installed"
	status=0
	sh "${work}/udm-iptv-restore" --check >"${work}/output" 2>&1 || status=$?
	test "${status}" = "${want}"
	test ! -e "${work}/apt"
	test ! -e "${work}/network"
	test ! -e "${work}/activation"
}

reject_restore() {
	reset_calls
	if sh "${work}/udm-iptv-restore" >"${work}/output" 2>&1; then
		echo "FAIL recovery unexpectedly succeeded: $1" >&2
		exit 1
	fi
	grep -Fq "$1" "${work}/output"
	test ! -e "${work}/apt"
	test ! -e "${work}/network"
	test ! -e "${work}/activation"
}

reject_restore "Missing saved package or checksum"
check_readiness 1
test ! -e "${work}/state/udm-iptv.deb.sha256"
cp "${work}/package.deb" "${work}/state/udm-iptv.deb"
reject_restore "Missing saved package or checksum"
printf '%s\n' "${package_sha}" >"${work}/state/udm-iptv.deb.sha256"
check_readiness 0
printf 'corruption\n' >>"${work}/state/udm-iptv.deb"
check_readiness 1
reject_restore "checksum mismatch"
cp "${work}/package.deb" "${work}/state/udm-iptv.deb"
printf '../../another-file\n' >"${work}/state/udm-iptv.deb.sha256"
reject_restore "Invalid saved package checksum"
printf '%s\n' "${package_sha}" >"${work}/state/udm-iptv.deb.sha256"
TEST_STATE_PERMISSIONS=1000:700
export TEST_STATE_PERMISSIONS
reject_restore "root-owned directory"
TEST_STATE_PERMISSIONS=0:777
reject_restore "root-owned directory"
unset TEST_STATE_PERMISSIONS
rm "${work}/state/udm-iptv.deb"
ln -s "${work}/package.deb" "${work}/state/udm-iptv.deb"
reject_restore "Missing saved package or checksum"
rm "${work}/state/udm-iptv.deb"
cp "${work}/package.deb" "${work}/state/udm-iptv.deb"

reset_calls
sh "${work}/udm-iptv-restore" >"${work}/output" 2>&1
grep -Fq 'Installing the verified package' "${work}/output"
test -e "${work}/apt"
grep -Fqx 'start udm-iptv' "${work}/activation"
test "$(wc -l <"${work}/activation" | tr -d ' ')" = 2
grep -Fqx '6' "${work}/sleeps"
grep -Fq 'Restored udm-iptv, the service is active.' "${work}/output"
test ! -e "${work}/network"

TEST_PROXY_DELAY=2
export TEST_PROXY_DELAY
reset_calls
sh "${work}/udm-iptv-restore" >"${work}/output" 2>&1
test "$(cat "${work}/waited")" = 2
grep -Fq 'Restored udm-iptv, the service is active.' "${work}/output"
unset TEST_PROXY_DELAY

for failure in missing pid process restart inactive disabled; do
	TEST_HEALTH_FAILURE="${failure}"
	TEST_UNIT_ENABLED=enabled
	[ "${failure}" != disabled ] || TEST_UNIT_ENABLED=disabled
	export TEST_HEALTH_FAILURE TEST_UNIT_ENABLED
	reset_calls
	if sh "${work}/udm-iptv-restore" >"${work}/output" 2>&1; then
		echo "FAIL recovery accepted unhealthy service: ${failure}" >&2
		exit 1
	fi
	grep -Fq 'service is not healthy' "${work}/output"
	! grep -Fq 'Restored udm-iptv' "${work}/output"
	test -e "${work}/diagnostics"
	test ! -e "${work}/network"
	if [ "${failure}" = missing ]; then
		test "$(cat "${work}/waited")" = 3
		grep -Fq 'proxy did not become ready' "${work}/output"
	fi
done
unset TEST_HEALTH_FAILURE TEST_UNIT_ENABLED

sed "s|/var/lib/dpkg/lock|${work}/package-manager.lock|g; s|/proc/locks|${work}/locks|g" \
	"${work}/udm-iptv-restore" >"${work}/restore-with-lock"
touch "${work}/package-manager.lock"
printf '1: POSIX ADVISORY WRITE 123 00:401:12345 0 EOF\n' >"${work}/locks"
reset_calls
if TEST_LOCK_ID=4194305:12345 UDM_IPTV_LOCK_TIMEOUT=0 \
	sh "${work}/restore-with-lock" >"${work}/output" 2>&1; then
	echo "FAIL recovery ignored the package-manager lock" >&2
	exit 1
fi
grep -Fq 'Another package manager still holds the lock' "${work}/output"
test ! -e "${work}/apt"
printf '1: POSIX ADVISORY WRITE 123 08:01:12345 0 EOF\n' >"${work}/locks"
TEST_LOCK_ID=4194305:12345 sh "${work}/restore-with-lock" >"${work}/output" 2>&1
test -e "${work}/apt"
rm "${work}/package-manager.lock"

reset_calls
touch "${work}/installed"
sh "${work}/udm-iptv-restore" >"${work}/output" 2>&1
grep -Fq 'already running' "${work}/output"
test ! -e "${work}/apt"

installer_status() {
	want=$1
	reset_calls
	status=0
	sh "${root}/install.sh" >"${work}/output" 2>&1 || status=$?
	if [ "${status}" -ne "${want}" ]; then
		cat "${work}/output" >&2
		echo "FAIL installer exit ${status}, expected ${want}" >&2
		exit 1
	fi
	test ! -e "${work}/apt"
	if [ "${want}" = 88 ]; then
		test -e "${work}/inspected"
	else
		test ! -e "${work}/inspected"
	fi
}

UDM_IPTV_PACKAGE="${work}/package.deb"
export UDM_IPTV_PACKAGE
installer_status 1
UDM_IPTV_SHA256="${archive_sha}"
export UDM_IPTV_SHA256
installer_status 1
UDM_IPTV_SHA256=bad
installer_status 1
UDM_IPTV_SHA256="${package_sha}"
installer_status 88
UDM_IPTV_PACKAGE=https://example.invalid/package.deb
installer_status 88
unset UDM_IPTV_PACKAGE UDM_IPTV_SHA256
installer_status 88
test -e "${work}/attestation"
TEST_GH_REJECT=1
export TEST_GH_REJECT
installer_status 1
grep -Fq 'Release attestation verification failed' "${work}/output"
UDM_IPTV_SHA256="${package_sha}"
export UDM_IPTV_SHA256
installer_status 1
unset UDM_IPTV_SHA256 TEST_GH_REJECT
TEST_GH_VERSION=2.101.9
export TEST_GH_VERSION
installer_status 1
test ! -e "${work}/attestation"
TEST_GH_VERSION=2.102.0-rc.1
installer_status 1
TEST_GH_VERSION=unknown
installer_status 1
TEST_GH_VERSION=3.0.0
installer_status 88
unset TEST_GH_VERSION
TEST_RELEASE_DIGEST=
export TEST_RELEASE_DIGEST
installer_status 1
TEST_RELEASE_DIGEST="sha256:${archive_sha}"
installer_status 1
unset TEST_RELEASE_DIGEST

UDM_IPTV_RUN=123
UDM_IPTV_TOKEN=test-token
export UDM_IPTV_RUN UDM_IPTV_TOKEN
installer_status 88
test -e "${work}/extracted"
TEST_ARTIFACT_DIGEST="sha256:${package_sha}"
export TEST_ARTIFACT_DIGEST
installer_status 1
test ! -e "${work}/extracted"
TEST_ARTIFACT_DIGEST=
installer_status 1
test ! -e "${work}/extracted"

# Exercise the exact persistence code, replacing pre-existing symlinks rather
# than writing through them, then restore from the resulting integrity record.
(
	UDM_IPTV_SOURCE_ONLY=1
	# shellcheck source=install.sh
	. "${root}/install.sh"
	dest="${work}/verified"
	mkdir "${dest}"
	cp "${work}/package.deb" "${dest}/udm-iptv.deb"
	package_checksum="${package_sha}"
	printf 'must not change\n' >"${work}/outside"
	mkdir "${work}/outside-directory"
	for cache_target in "${work}/outside" "${work}/outside-directory"; do
		rm "${work}/state/udm-iptv.deb" "${work}/state/udm-iptv.deb.sha256"
		ln -s "${cache_target}" "${work}/state/udm-iptv.deb"
		ln -s "${cache_target}" "${work}/state/udm-iptv.deb.sha256"
		save_recovery_package
		test ! -L "${work}/state/udm-iptv.deb"
		test ! -L "${work}/state/udm-iptv.deb.sha256"
		grep -Fqx 'must not change' "${work}/outside"
		test -z "$(ls -A "${work}/outside-directory")"
		cmp "${work}/package.deb" "${work}/state/udm-iptv.deb"
		grep -Fqx "${package_sha}" "${work}/state/udm-iptv.deb.sha256"
	done
)
reset_calls
sh "${work}/udm-iptv-restore" >"${work}/output" 2>&1
test -e "${work}/apt"
test ! -e "${work}/network"

# Redirect installation paths and debconf data; never consult host state.
sed "s|/usr/lib/udm-iptv/|${work}/lib/|g; s|/var/cache/debconf/|${work}/debconf/|g; s|/etc/udm-iptv.conf|${work}/config|g" \
	"${root}/udm-iptv" >"${work}/udm-iptv"
mkdir "${work}/debconf" "${work}/outside-helper-directory"
printf 'Name: udm-iptv/wan-interface\nType: string\n' >"${work}/debconf/templates.dat"
printf 'udm-iptv/wan-interface\teth4\n' >"${work}/debconf/values"
printf 'must not change\n' >"${work}/outside-helper"
cp "${root}/udm-iptv-restore" "${work}/lib/udm-iptv-restore"
for helper_target in "${work}/outside-helper" "${work}/outside-helper-directory"; do
	rm -f "${work}/state/udm-iptv-restore"
	ln -s "${helper_target}" "${work}/state/udm-iptv-restore"
	UDM_IPTV_DEBCONF_VALUES="${work}/debconf/values" \
		sh "${work}/udm-iptv" persist >"${work}/output" 2>&1
	test ! -L "${work}/state/udm-iptv-restore"
	cmp "${work}/lib/udm-iptv-restore" "${work}/state/udm-iptv-restore"
	grep -Fqx 'must not change' "${work}/outside-helper"
	test -z "$(ls -A "${work}/outside-helper-directory")"
done
printf '\n# Updated fixture helper.\n' >>"${work}/lib/udm-iptv-restore"
UDM_IPTV_DEBCONF_VALUES="${work}/debconf/values" \
	sh "${work}/udm-iptv" persist >"${work}/output" 2>&1
cmp "${work}/lib/udm-iptv-restore" "${work}/state/udm-iptv-restore"
rm "${work}/lib/udm-iptv-restore"
cp "${root}/udm-iptv-restore" "${work}/state/udm-iptv-restore"
chmod 700 "${work}/state/udm-iptv-restore"
reset_calls
touch "${work}/installed"
sh "${work}/udm-iptv" restore --check >"${work}/output" 2>&1
grep -Fq 'Recovery package integrity check passed' "${work}/output"
test ! -e "${work}/activation"
test ! -e "${work}/apt"
rm "${work}/lib/install.sh"
if sh "${work}/udm-iptv" upgrade >"${work}/output" 2>&1; then
	echo "FAIL missing installer must fail closed" >&2
	exit 1
fi
grep -Fq 'refusing to download' "${work}/output"
test ! -e "${work}/network"
if sh "${work}/udm-iptv" upgrade --branch master >"${work}/output" 2>&1; then
	echo "FAIL removed branch option must be rejected" >&2
	exit 1
fi
test ! -e "${work}/network"

echo OK
