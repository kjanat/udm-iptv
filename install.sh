#!/bin/sh
# Installation script for the udm-iptv service
#
# Copyright (C) 2022 Fabian Mastenbroek.
#
# This program is free software; you can redistribute it and/or modify
# it under the terms of the GNU General Public License as published by
# the Free Software Foundation; either version 2 of the License, or
# (at your option) any later version.

set -e

UDM_IPTV_VERSION="${UDM_IPTV_VERSION:-4.3.2}"
UDM_IPTV_REPOSITORY="${UDM_IPTV_REPOSITORY:-kjanat/udm-iptv}"
UDM_IPTV_STATE_DIR="${UDM_IPTV_STATE_DIR:-/data/udm-iptv}"
UDM_IPTV_RUN="${UDM_IPTV_RUN:-}"
UDM_IPTV_PR="${UDM_IPTV_PR:-}"
UDM_IPTV_TOKEN="${UDM_IPTV_TOKEN:-${GITHUB_TOKEN:-}}"
UDM_IPTV_TIMEOUT_SECONDS="${UDM_IPTV_TIMEOUT_SECONDS:-900}"
UDM_IPTV_FORCE="${UDM_IPTV_FORCE:-false}"
UDM_IPTV_PRERELEASE="${UDM_IPTV_PRERELEASE:-false}"
UDM_IPTV_SHA256="${UDM_IPTV_SHA256:-}"

case "${UDM_IPTV_PR}" in
	*/*\#*)
		UDM_IPTV_REPOSITORY="${UDM_IPTV_PR%\#*}"
		UDM_IPTV_PR="${UDM_IPTV_PR##*\#}"
		;;
	*) ;;
esac

api="https://api.github.com/repos/${UDM_IPTV_REPOSITORY}"

# Puts the response in api_body and the exit status of curl in api_status. An
# empty body means a failed request or an answer without the wanted field, which
# api_status tells apart.
api_fetch() {
	api_status=0
	if [ -n "${UDM_IPTV_TOKEN}" ]; then
		api_body=$(curl -fsSL --proto '=https' --proto-redir '=https' -H "Authorization: Bearer ${UDM_IPTV_TOKEN}" "$@") || api_status=$?
	else
		api_body=$(curl -fsSL --proto '=https' --proto-redir '=https' "$@") || api_status=$?
	fi
}

# Every caller treats an empty answer as a failure, so a failed request yields
# nothing instead of aborting the script.
api_get() {
	api_fetch "$@"
	printf '%s\n' "${api_body}"
}

json_field() {
	sed -n "s/.*\"$1\": *\"\{0,1\}\([^\",}]*\)\"\{0,1\}.*/\1/p" | head -n 1
}

pick_latest_tag() {
	tr '}' '\n' | while IFS= read -r obj; do
		tag=$(printf '%s\n' "${obj}" | json_field tag_name)
		[ -n "${tag}" ] || continue
		draft=$(printf '%s\n' "${obj}" | json_field draft)
		pre=$(printf '%s\n' "${obj}" | json_field prerelease)
		[ "${draft}" != true ] || continue
		if [ "${UDM_IPTV_PRERELEASE}" != true ] && [ "${pre}" = true ]; then
			continue
		fi
		printf '%s\n' "${tag}"
		break
	done
}

plausible_debs() {
	jq -r '.assets[].name' | while IFS= read -r name; do
		case "${name}" in
			udm-iptv*.deb) ;;
			*) continue ;;
		esac
		case "${name}" in
			*dbgsym* | *.udeb | *-src.deb | *_src.deb) continue ;;
			*) ;;
		esac
		printf '%s\n' "${name}"
	done | sort -u
}

count_lines() {
	sed '/^$/d' | wc -l
}

release_deb_package() {
	tag=$1
	body=$2
	if ! command -v jq >/dev/null 2>&1; then
		echo "error: jq is required to select a release asset; install jq or use an explicit package and checksum." >&2
		return 1
	fi
	debs=$(printf '%s\n' "${body}" | plausible_debs)
	n=$(printf '%s\n' "${debs}" | count_lines)
	n=$(printf '%s' "${n}" | tr -d ' ')
	if [ "${n}" != 1 ]; then
		echo "error: expected exactly one udm-iptv .deb on ${tag}, found ${n}:" >&2
		printf '%s\n' "${debs}" >&2
		return 1
	fi
	printf '%s\n' "${debs}"
}

release_asset_digest() {
	jq -er --arg name "$1" '
		[.assets[] | select(.name == $name) | .digest]
		| if length == 1 then .[0] else error("ambiguous release asset") end
	'
}

verify_sha256() {
	file=$1
	expected=$2
	case "${expected}" in
		"" | *[!0-9a-fA-F]*)
			echo "error: A trusted SHA-256 checksum is required for ${file}." >&2
			return 1
			;;
		*) ;;
	esac
	if [ "${#expected}" -ne 64 ]; then
		echo "error: Expected a 64-digit SHA-256 checksum for ${file}." >&2
		return 1
	fi
	actual=$(sha256sum "${file}") || return 1
	actual=${actual%% *}
	expected=$(printf '%s' "${expected}" | tr 'A-F' 'a-f')
	if [ "${actual}" != "${expected}" ]; then
		echo "error: SHA-256 checksum mismatch for ${file}; refusing installation." >&2
		return 1
	fi
}

verify_release_attestation() {
	attested_package=$1
	attested_ref=$2
	if ! command -v gh >/dev/null 2>&1; then
		echo "error: Release verification requires GitHub CLI >= 2.102.0 from a trusted installation." >&2
		return 1
	fi
	gh_version=$(gh --version | sed -n '1s/^gh version \([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\) .*/\1/p')
	if [ -z "${gh_version}" ]; then
		echo "error: Cannot determine a stable GitHub CLI version; require >= 2.102.0." >&2
		return 1
	fi
	gh_major=${gh_version%%.*}
	gh_minor=${gh_version#*.}
	gh_minor=${gh_minor%%.*}
	if [ "${gh_major}" -lt 2 ] || { [ "${gh_major}" -eq 2 ] && [ "${gh_minor}" -lt 102 ]; }; then
		echo "error: GitHub CLI ${gh_version} is too old for release verification; require >= 2.102.0." >&2
		return 1
	fi
	if ! GH_HOST=github.com GH_TOKEN="${UDM_IPTV_TOKEN:-${GH_TOKEN:-}}" \
		gh attestation verify "${attested_package}" \
		--hostname github.com \
		--repo "${UDM_IPTV_REPOSITORY}" \
		--cert-identity "https://github.com/${UDM_IPTV_REPOSITORY}/.github/workflows/release.yml@${attested_ref}" \
		--source-ref "${attested_ref}" \
		--cert-oidc-issuer https://token.actions.githubusercontent.com \
		--predicate-type https://slsa.dev/provenance/v1 \
		--deny-self-hosted-runners; then
		echo "error: Release attestation verification failed; refusing installation." >&2
		return 1
	fi
}

prepare_recovery_state() {
	if [ -L "${UDM_IPTV_STATE_DIR}" ]; then
		echo "error: Refusing a symlink as the recovery state directory." >&2
		return 1
	fi
	if [ -e "${UDM_IPTV_STATE_DIR}" ]; then
		owner=$(stat -c '%u' "${UDM_IPTV_STATE_DIR}")
		mode=$(stat -c '%a' "${UDM_IPTV_STATE_DIR}")
		if [ "${owner}" != 0 ] || [ "$((0${mode} & 0022))" -ne 0 ]; then
			echo "error: Recovery state must be root-owned and not group/other writable." >&2
			return 1
		fi
	fi
	install -d -m 700 -o root -g root "${UDM_IPTV_STATE_DIR}"
}

save_recovery_package() {
	saved=$(mktemp -d "${UDM_IPTV_STATE_DIR}/.package.XXXXXX")
	cp "${dest}/udm-iptv.deb" "${saved}/udm-iptv.deb"
	verify_sha256 "${saved}/udm-iptv.deb" "${package_checksum}"
	printf '%s\n' "${package_checksum}" >"${saved}/udm-iptv.deb.sha256"
	chown root:root "${saved}/udm-iptv.deb" "${saved}/udm-iptv.deb.sha256"
	chmod 600 "${saved}/udm-iptv.deb" "${saved}/udm-iptv.deb.sha256"
	mv -fT "${saved}/udm-iptv.deb" "${UDM_IPTV_STATE_DIR}/udm-iptv.deb"
	mv -fT "${saved}/udm-iptv.deb.sha256" "${UDM_IPTV_STATE_DIR}/udm-iptv.deb.sha256"
	rmdir "${saved}"
	saved=
}

# The Go package ships this file, and it supervises the proxy from its own
# process instead of being the proxy.
UDM_IPTV_GO_MARKER="${UDM_IPTV_GO_MARKER:-/usr/share/udm-iptv/go-package}"

# service_process reads a process's arguments, one per line, and names the
# argument that identifies a healthy udm-iptv service.
service_process() {
	while IFS= read -r process_argument; do
		case "${process_argument}" in
			improxy | */improxy | igmpproxy | */igmpproxy)
				printf '%s\n' "${process_argument}"
				return 0
				;;
			udm-iptv | */udm-iptv)
				if [ -e "${UDM_IPTV_GO_MARKER}" ]; then
					printf '%s\n' "${process_argument}"
					return 0
				fi
				;;
			*) ;;
		esac
	done
	echo unknown
}

proxy_process() {
	process_pid=$1
	if [ ! -r "/proc/${process_pid}/cmdline" ]; then
		echo unknown
		return
	fi
	tr '\000' '\n' <"/proc/${process_pid}/cmdline" | service_process
}

service_failure() {
	echo "error: udm-iptv was installed, but the service is not healthy: $1" >&2
	if command -v udm-iptv >/dev/null 2>&1; then
		udm-iptv diagnose >&2 || systemctl status udm-iptv.service --no-pager >&2 || true
	else
		systemctl status udm-iptv.service --no-pager >&2 || true
	fi
	exit 1
}

verify_service() {
	start_timeout=${UDM_IPTV_SERVICE_START_TIMEOUT_SECONDS:-30}
	stability_seconds=${UDM_IPTV_SERVICE_STABILITY_SECONDS:-6}
	enabled_state=$(systemctl is-enabled udm-iptv.service 2>&1) || true
	[ "${enabled_state}" = "enabled" ] \
		|| service_failure "unit state is ${enabled_state:-unknown}"

	waited=0
	ready=false
	active_state=unknown
	main_pid=0
	main_process=unknown
	while [ "${waited}" -lt "${start_timeout}" ]; do
		active_state=$(systemctl is-active udm-iptv.service 2>&1) || true
		if [ "${active_state}" = "active" ]; then
			main_pid=$(systemctl show udm-iptv.service --property MainPID --value)
			if [ -n "${main_pid}" ] && [ "${main_pid}" -gt 0 ]; then
				main_process=$(proxy_process "${main_pid}")
				if [ "${main_process}" != "unknown" ]; then
					ready=true
					break
				fi
			fi
		fi
		sleep 1
		waited=$((waited + 1))
	done
	[ "${ready}" = "true" ] \
		|| service_failure "proxy did not become ready within ${start_timeout} seconds (unit ${active_state}, process ${main_process})"

	restarts=$(systemctl show udm-iptv.service --property NRestarts --value)

	# RestartSec is five seconds. Observe beyond it so a briefly active crash loop
	# cannot be reported as a successful installation.
	sleep "${stability_seconds}"
	observed_state=$(systemctl is-active udm-iptv.service 2>&1) || true
	observed_main_pid=$(systemctl show udm-iptv.service --property MainPID --value)
	observed_process=$(proxy_process "${observed_main_pid}")
	observed_restarts=$(systemctl show udm-iptv.service --property NRestarts --value)
	[ "${observed_state}" = "active" ] \
		&& [ "${observed_main_pid}" = "${main_pid}" ] \
		&& [ "${observed_process}" = "${main_process}" ] \
		&& [ "${observed_restarts}" = "${restarts}" ] \
		|| service_failure "unit did not remain stable"
}

if [ "${UDM_IPTV_SOURCE_ONLY:-}" = 1 ]; then
	return 0
fi

if command -v unifi-os >/dev/null 2>&1; then
	echo "error: You need to be in UniFi OS to run the installer."
	echo "Please run the following command to enter UniFi OS:"
	echo
	printf "\t unifi-os shell\n"
	exit 1
fi

skip_installed=false
check_installed_version() {
	version=$1
	skip_installed=false
	[ "${UDM_IPTV_FORCE}" != true ] || return 0
	installed=$(dpkg-query -W -f='${Version}' udm-iptv 2>/dev/null) || installed=
	if [ "${installed}" = "${version}" ]; then
		echo "udm-iptv ${version} is already installed. Use --force to reinstall."
		skip_installed=true
	fi
}

resolve_head() {
	api_get "${api}/pulls/${UDM_IPTV_PR}" | json_field sha
}

resolve_run() {
	if [ -n "${UDM_IPTV_PR}" ]; then
		api_get "${api}/actions/workflows/build.yml/runs?head_sha=$1&event=pull_request&per_page=1" | json_field id
	elif [ "${UDM_IPTV_RUN}" = "latest" ]; then
		api_get "${api}/actions/runs?status=success&per_page=1" | json_field id
	else
		echo "${UDM_IPTV_RUN}"
	fi
}

await_run() {
	waited=0
	while [ "${waited}" -lt "${UDM_IPTV_TIMEOUT_SECONDS}" ]; do
		# A failed request is retried, since only an answered request tells us
		# whether the run exists.
		api_fetch "${api}/actions/runs/$1"
		if [ "${api_status}" -eq 0 ]; then
			status=$(printf '%s\n' "${api_body}" | json_field status)
			case "${status}" in
				completed) return 0 ;;
				"")
					echo "error: Workflow run $1 not found in ${UDM_IPTV_REPOSITORY}."
					return 1
					;;
				*) echo "Waiting for run $1 to complete (${status})..." ;;
			esac
		else
			echo "Waiting for the API to answer about run $1..."
		fi
		sleep 15
		waited=$((waited + 15))
	done
	echo "error: Run $1 did not complete within ${UDM_IPTV_TIMEOUT_SECONDS}s."
	return 1
}

dest=
saved=
cleanup() {
	if [ -n "${saved}" ]; then
		rm -rf "${saved}"
	fi
	if [ -n "${dest}" ]; then
		rm -rf "${dest}"
	fi
}
trap cleanup EXIT

dest=$(mktemp -d)
release_ref=

if [ -n "${UDM_IPTV_RUN}" ] || [ -n "${UDM_IPTV_PR}" ]; then
	if [ -n "${UDM_IPTV_PR}" ]; then
		head=$(resolve_head)
		[ -n "${head}" ] || {
			echo "error: Pull request ${UDM_IPTV_PR} not found in ${UDM_IPTV_REPOSITORY}."
			exit 1
		}
		echo "Pull request ${UDM_IPTV_PR} is at ${head}."
		run=$(resolve_run "${head}")
	else
		run=$(resolve_run)
	fi

	[ -n "${run}" ] || {
		echo "error: No workflow run found in ${UDM_IPTV_REPOSITORY}."
		exit 1
	}

	await_run "${run}"

	api_fetch "${api}/actions/runs/${run}"
	[ "${api_status}" -eq 0 ] || {
		echo "error: Could not read the result of run ${run}."
		exit 1
	}
	conclusion=$(printf '%s\n' "${api_body}" | json_field conclusion)
	[ "${conclusion}" = "success" ] || {
		echo "error: Run ${run} concluded ${conclusion}."
		exit 1
	}

	artifacts=$(api_get "${api}/actions/runs/${run}/artifacts?name=build-artifacts")
	zip=$(printf '%s\n' "${artifacts}" | json_field archive_download_url)
	[ -n "${zip}" ] || {
		echo "error: Run ${run} has no build-artifacts artifact."
		exit 1
	}

	expired=$(printf '%s\n' "${artifacts}" | json_field expired)
	[ "${expired}" != "true" ] || {
		echo "error: The artifact of run ${run} has expired."
		exit 1
	}

	if [ -z "${UDM_IPTV_TOKEN}" ]; then
		echo "error: Downloading a workflow artifact requires a token."
		echo "Set UDM_IPTV_TOKEN to a personal access token with 'actions:read',"
		echo "or install from a release instead."
		exit 1
	fi

	artifact_digest=$(printf '%s\n' "${artifacts}" | json_field digest)
	echo "warning: Workflow artifacts are not release-attested; their code and workflow must be trusted." >&2
	echo "Downloading artifact of run ${run}..."
	curl -fsSL --proto '=https' --proto-redir '=https' -H "Authorization: Bearer ${UDM_IPTV_TOKEN}" -o "${dest}/artifact.zip" "${zip}"
	case "${artifact_digest}" in
		sha256:*) verify_sha256 "${dest}/artifact.zip" "${artifact_digest#sha256:}" ;;
		*)
			echo "error: Run ${run} has no SHA-256 artifact digest." >&2
			exit 1
			;;
	esac
	busybox unzip -o -q -d "${dest}" "${dest}/artifact.zip"

	deb=$(find "${dest}" -name '*.deb' | head -n 1)
	[ -n "${deb}" ] || {
		echo "error: No package found in the artifact of run ${run}."
		exit 1
	}
	mv "${deb}" "${dest}/udm-iptv.deb"
	# The archive digest covers the extracted package; an explicit pin is an
	# additional check, not a way to bypass archive verification.
	if [ -n "${UDM_IPTV_SHA256}" ]; then
		verify_sha256 "${dest}/udm-iptv.deb" "${UDM_IPTV_SHA256}"
	fi
else
	if [ -z "${UDM_IPTV_PACKAGE:-}" ] && [ "${UDM_IPTV_VERSION}" = "latest" ]; then
		if [ "${UDM_IPTV_PRERELEASE}" = true ]; then
			latest_tag=$(api_get "${api}/releases?per_page=30" | pick_latest_tag)
		else
			latest_tag=$(api_get "${api}/releases/latest" | json_field tag_name)
		fi
		[ -n "${latest_tag}" ] || {
			echo "error: Could not resolve the latest release of ${UDM_IPTV_REPOSITORY}."
			exit 1
		}
		UDM_IPTV_VERSION=${latest_tag#v}
		echo "Latest release is ${latest_tag}."
	fi
	if [ -z "${UDM_IPTV_PACKAGE:-}" ]; then
		UDM_IPTV_VERSION=${UDM_IPTV_VERSION#v}
		check_installed_version "${UDM_IPTV_VERSION}"
		[ "${skip_installed}" != true ] || exit 0
		release_json=$(api_get "${api}/releases/tags/v${UDM_IPTV_VERSION}")
		[ -n "${release_json}" ] || {
			echo "error: Could not resolve release v${UDM_IPTV_VERSION} of ${UDM_IPTV_REPOSITORY}."
			exit 1
		}
		deb_name=$(release_deb_package "v${UDM_IPTV_VERSION}" "${release_json}")
		release_ref="refs/tags/v${UDM_IPTV_VERSION}"
		if [ -z "${UDM_IPTV_SHA256}" ]; then
			if ! release_digest=$(printf '%s\n' "${release_json}" | release_asset_digest "${deb_name}"); then
				echo "error: Cannot read release asset digest; supply UDM_IPTV_SHA256 from a trusted source." >&2
				exit 1
			fi
			case "${release_digest}" in
				sha256:*) UDM_IPTV_SHA256=${release_digest#sha256:} ;;
				*)
					echo "error: Release asset has no SHA-256 digest; supply UDM_IPTV_SHA256 from a trusted source." >&2
					exit 1
					;;
			esac
		fi
		UDM_IPTV_PACKAGE="https://github.com/${UDM_IPTV_REPOSITORY}/releases/download/v${UDM_IPTV_VERSION}/${deb_name}"
	fi

	case "${UDM_IPTV_PACKAGE}" in
		http://* | https://*)
			echo "Downloading ${UDM_IPTV_PACKAGE}..."
			curl -fsSL -o "${dest}/udm-iptv.deb" "${UDM_IPTV_PACKAGE}"
			;;
		*)
			echo "Using ${UDM_IPTV_PACKAGE}..."
			cp "${UDM_IPTV_PACKAGE}" "${dest}/udm-iptv.deb"
			;;
	esac
	verify_sha256 "${dest}/udm-iptv.deb" "${UDM_IPTV_SHA256}"
	if [ -n "${release_ref}" ]; then
		verify_release_attestation "${dest}/udm-iptv.deb" "${release_ref}"
	else
		echo "warning: Explicit packages use the supplied checksum as their trust anchor, not release attestation verification." >&2
	fi
fi

package_checksum=$(sha256sum "${dest}/udm-iptv.deb")
package_checksum=${package_checksum%% *}
package_version=$(dpkg-deb -f "${dest}/udm-iptv.deb" Version)
check_installed_version "${package_version}"
[ "${skip_installed}" != true ] || exit 0

if [ -d "$(dirname "${UDM_IPTV_STATE_DIR}")" ]; then
	prepare_recovery_state
fi

# Fix permissions on the packages
chown _apt:root "${dest}/udm-iptv.deb"

echo "Installing packages..."

# Update APT sources (best effort)
apt-get update >/dev/null || true

# Install dialog package for interactive install
apt-get install -q -y dialog >/dev/null || echo "Failed to install dialog... Using readline frontend"

# Install udm-iptv
if [ "${UDM_IPTV_FORCE}" = true ]; then
	DIALOGOPTS="${DIALOGOPTS:+${DIALOGOPTS} }--keep-tite" \
		apt-get install --reinstall -o Acquire::AllowUnsizedPackages=1 -q "${dest}/udm-iptv.deb"
else
	DIALOGOPTS="${DIALOGOPTS:+${DIALOGOPTS} }--keep-tite" \
		apt-get install -o Acquire::AllowUnsizedPackages=1 -q "${dest}/udm-iptv.deb"
fi

verify_service

# Keep the package next to the saved answers so that a firmware update can be
# recovered from without network access
if [ -d "$(dirname "${UDM_IPTV_STATE_DIR}")" ]; then
	save_recovery_package
fi

echo "Installation successful... You can find your configuration at /etc/udm-iptv.conf."
echo
echo "Use the following command to reconfigure the script:"
echo
printf "\t udm-iptv reconfigure\n"
