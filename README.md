# IPTV on UniFi OS

This document describes how to set up IPTV on UniFi routing devices based on UniFi OS, such as the UniFi Dream Machine (UDM) or the UniFi Dream Router (UDR). These instructions have been tested with the IPTV network from KPN (ISP in the Netherlands). However, the general approach should be applicable for other ISPs as well.

For getting IPTV to work on the legacy UniFi Security Gateway, please refer to the [following guide](https://github.com/basmeerman/unifi-usg-kpn).

## Contents

1. [Tested Devices](#tested-devices)
2. [Global Design](#global-design)
3. [Prerequisites](#prerequisites)
4. [Setting up Internet Connection](#setting-up-internet-connection)
5. [Configuring Internal LAN](#configuring-internal-lan)
6. [Configuring Helper Tool](#configuring-helper-tool)
7. [Troubleshooting and Known Issues](#troubleshooting)

## Tested Devices

The installation and firmware-restoration lifecycle is exercised in CI using firmware images from Ubiquiti for these models:

| Model          | Line                        | Firmware platform |
| -------------- | --------------------------- | ----------------- |
| UDM            | Dream Machines              | `UDM`             |
| UDM-Beast      | Dream Machines              | `UDMEA4C`         |
| UDM-Pro        | Dream Machines              | `UDMPRO`          |
| UDM-Pro-Max    | Dream Machines              | `UDMPROMAX`       |
| UDM-SE         | Dream Machines              | `UDMPROSE`        |
| UDR            | Dream Routers               | `UDR`             |
| UDR-5G-Max     | Dream Routers               | `UDR5G`           |
| UDR-7          | Dream Routers               | `UDR7`            |
| UDW            | Dream Wall                  | `UDW`             |
| UCG-Fiber      | Cloud Gateways              | `UCGF`            |
| UCG-Industrial | Cloud Gateways              | `UCGA6AD`         |
| UCG-Max        | Cloud Gateways              | `UCGMAX`          |
| UCG-Ultra      | Cloud Gateways              | `UDRULT`          |
| EF-Core        | Enterprise Firewall Core    | `EFGCORE`         |
| EFG            | Enterprise Fortress Gateway | `UDMENT`          |
| Express        | Express                     | `UX`              |
| Express 7      | Express 7                   | `UXMAX`           |

Ubiquiti's platform codes do not track its product lines. `UDRULT` is a Cloud Gateway Ultra and `UDMENT` is an Enterprise Fortress Gateway, so the line is worth reading before the code.

The model list and the firmware versions come from Ubiquiti's own catalogue, so a console Ubiquiti adds appears here without this table being the thing that decides it.

For every pull request, the test installs the package on the previous firmware, persists it, transitions to the newest firmware that predates the pull request, and exercises the real restore unit. The five Dream Machines additionally run a 5.1.33 to 6.0.7 transition, using builds named by hand because Ubiquiti announces Early Access on community.ui.com and never indexes it in the firmware API. UDM Pro has additionally been verified on physical hardware across UniFi OS 5.1.26 to 5.1.31, including automatic package restoration and working live television.

A user also reported successful automatic recovery and live television on a physical UCG Ultra across UniFi OS 5.1.33 to 6.0.19 using the earlier recovery-hardened 4.3.2 test build. A subsequent manual upgrade to 4.3.2.rcovery.1 passed installer health and recovery-integrity checks, and live television worked. Physical firmware recovery of that newer build, channel switching and long-duration playback have not been separately verified. The remaining models have not yet been verified on physical hardware by this fork.

## Global Design

```text
        Fiber
          |
    +----------+
    | FTTH NTU |
    +----------+
          |
      VLAN4 - IPTV
      VLAN6 - Internet
          |
      +--------+
      | Router |  - Ubiquiti UniFi device
      +--------+
          |
         LAN
          |
      +--------+
      | Switch |  - Ubiquiti UniFi Switch (Optional)
      +--------+
       |  |  |
       |  |  +-----------------------------+
       |  |                                |
       |  +-----------------+              |
       |                    |              |
+--------------+       +---------+      +-----+
| IPTV Decoder |       | WiFi AP |      | ... |
+--------------+       +---------+      +-----+
  - KPN IPTV
  - Netflix
```

## Prerequisites

Make sure you check the following prerequisites before trying the other steps:

1. The kernel on your UniFi device must support multicast routing in order to support IPTV. Please upgrade to the latest firmware.
2. The switches in-between the IPTV decoder and the UniFi device should have IGMP snooping enabled. They do not need to be from Ubiquiti necessarily.
3. The FTTP NTU (or any other type of modem) of your ISP must be connected to one of the WAN ports of your UniFi device.

## Setting up Internet Connection

The first step is to set up your internet connection to your ISP with the UniFi device acting as modem, instead of some intermediate device. These steps might differ per ISP, so please check the requirements for your ISP.

Below, we describe the steps for KPN. Feel free to update this document with the steps necessary for your provider.

### KPN

If you are a customer of KPN, you can set up the WAN connection as follows:

1. In your UniFi Dashboard, go to **Settings > Internet**.
2. Select the WAN port that is connected to the FTTP NTU.
3. Enable **VLAN ID** and set it to 6 for KPN.
4. Set **IPv4 Connection** to *PPPoE*.
5. For KPN, **Username** should be set to `internet`.
6. For KPN, **Password** should be set to `internet`.

## Configuring Internal LAN

To operate correctly, the IPTV decoders on the internal LAN possibly require additional DHCP options. You can add these DHCP options as follows:

1. In your UniFi Dashboard, go to **Settings > Networks**.
2. Select the LAN network on which IPTV will be used. We recommend creating a separate LAN network for IPTV traffic if possible in order to reduce interference of other devices on the network.
3. Enable **Advanced Configuration > IGMP Snooping**, so IPTV traffic is only sent to devices that should receive it.

## Configuring Helper Tool

Next, we will use the udm-iptv package to get IPTV working on your LAN. This package uses [igmpproxy](https://github.com/pali/igmpproxy) to route multicast IPTV traffic between WAN and LAN.

### Installation

This fork is released from `kjanat/udm-iptv`; the installer and upgrade command resolve to this repository by default. Firmware recovery uses only the saved package.

SSH into your machine and execute the commands below in UniFi OS (not in UbiOS). Obtain the full installer commit and its SHA-256 checksum through a trusted channel, and review that revision before executing it. Replace both placeholders below; never substitute `master`, `HEAD` or a tag for the full commit. Do not pipe a downloaded script directly into a shell.

```sh
(
    set -eu
    INSTALLER_COMMIT='<reviewed-full-40-character-commit>'
    INSTALLER_SHA256='<trusted-installer-sha256>'
    case "${INSTALLER_COMMIT}" in
        *[!0-9a-f]*) echo 'A full lowercase commit SHA is required.' >&2; exit 1 ;;
    esac
    [ "${#INSTALLER_COMMIT}" -eq 40 ]
    work=$(mktemp -d)
    trap 'rm -rf "${work}"' EXIT
    curl -fsSL --proto '=https' --proto-redir '=https' \
        "https://raw.githubusercontent.com/kjanat/udm-iptv/${INSTALLER_COMMIT}/install.sh" \
        -o "${work}/install.sh"
    printf '%s  %s\n' "${INSTALLER_SHA256}" "${work}/install.sh" | sha256sum -c -
    sh "${work}/install.sh"
)
```

The installer never downloads a replacement for itself. Its bootstrap checksum authenticates nothing unless you trust the source of the expected checksum and have reviewed the pinned code.

Release installation requires an already trusted GitHub CLI **2.102.0 or newer**, `jq` and `sha256sum`. Install/update `gh` using its [official installation instructions](https://github.com/cli/cli/blob/trunk/docs/install_linux.md), not a binary downloaded by the IPTV installer. Authenticate `gh` on the device or provide `UDM_IPTV_TOKEN`/`GH_TOKEN` for attestation lookup. No verifier is downloaded automatically. See [Upgrading](#upgrading) for verification on a separate trusted machine when `gh` is unavailable on the device.

This script will install the `udm-iptv` package onto your device. The package also enables Bash completion for new SSH sessions. To enable it in the current session immediately, run:

```sh
. /etc/profile.d/udm-iptv-completion.sh
```

The installation process supports various pre-defined configuration profiles for popular IPTV providers. Below is a list of supported IPTV providers:

|  Provider | Country | Supported                                                                                                           |
| --------: | :-----: | ------------------------------------------------------------------------------------------------------------------- |
|       KPN |   NL    | Yes                                                                                                                 |
|    XS4ALL |   NL    | Yes                                                                                                                 |
|     Tweak |   NL    | Yes                                                                                                                 |
|    Solcon |   NL    | Yes                                                                                                                 |
|   Telekom |   DE    | [Manual configuration necessary](https://github.com/fabianishere/udm-iptv/discussions/8)                            |
| MagentaTV |   DE    | [Manual configuration necessary](https://github.com/fabianishere/udm-iptv/issues/2#issuecomment-1007413230)         |
|  Swisscom |   CH    | Yes                                                                                                                 |
|     Init7 |   CH    | Yes                                                                                                                 |
|       MEO |   PT    | Yes                                                                                                                 |
|        BT |   GB    | Yes                                                                                                                 |
|   Vivo SP |   BR    | Yes - Tested with GPON TP-Link TX-6610                                                                              |
|  Vivo GVT |   BR    | Yes - [Manual configuration necessary](https://github.com/fabianishere/udm-iptv/issues/167#issuecomment-1244797462) |
|   Telenor |   NO    | Yes                                                                                                                 |
|     Telia |   LT    | Yes - Tested with UCG-Industrial                                                                                    |
|    PostTV |   LU    | [Manual configuration necessary](https://github.com/fabianishere/udm-iptv/discussions/86#discussioncomment-2345968) |

If your ISP is not supported, you may select the *Custom* profile, which allows you manually configure the package to your needs. We appreciate if you share the configuration so others can also benefit. See the [profiles](profiles) directory for examples of existing configuration profiles.

<details>
<summary><h4>Installing a different build</h4></summary>

The installer reads the following environment variables:

| Variable                 | Description                                                                            |
| ------------------------ | -------------------------------------------------------------------------------------- |
| UDM_IPTV_VERSION         | Release to install (default `4.3.2`)                                                   |
| UDM_IPTV_REPOSITORY      | Repository to install from (default `kjanat/udm-iptv`)                                 |
| UDM_IPTV_PACKAGE         | Package to install, as a URL or a path on the device                                   |
| UDM_IPTV_SHA256          | Trusted package SHA-256; required for explicit packages, optional additional release pin |
| UDM_IPTV_STATE_DIR       | Directory to save the answers, configuration and package in (default `/data/udm-iptv`) |
| UDM_IPTV_PR              | Pull request whose build to install, as a number or `owner/repo#number`                |
| UDM_IPTV_RUN             | Workflow run whose build to install, or `latest` for the newest successful one         |
| UDM_IPTV_TOKEN           | Token with `actions:read`, required for `UDM_IPTV_PR` and `UDM_IPTV_RUN`               |
| UDM_IPTV_TIMEOUT_SECONDS | Seconds to wait for a workflow run to finish (default `900`)                           |

Artifacts are only downloadable with a token, including on public repositories. Release asset downloads are public, but release attestation lookup uses the GitHub CLI's authenticated API access.

Copy a token to the device, keeping it out of the command line:

```sh
gh auth token | ssh unifi 'cat > /tmp/.ghtok && chmod 600 /tmp/.ghtok'
```

For an existing installation, use its local installer to install a pull-request build, waiting for the workflow if it is still running. For a first installation, set these environment variables before executing the verified installer above.

```sh
ssh unifi 'UDM_IPTV_PR="kjanat/udm-iptv#123" UDM_IPTV_TOKEN=$(cat /tmp/.ghtok) \
    sh /usr/lib/udm-iptv/install.sh'
```

Remove the token when you are done:

```sh
ssh unifi 'rm -f /tmp/.ghtok'
```

</details>

The package installs a service that is started during the boot process of your UniFi device and that will set up the applications necessary to route IPTV traffic. After installation, the service is automatically started.

Your configuration is saved to `/data` so that it survives a firmware update. A firmware update removes the package itself, and the installation reinstalls itself on the next boot. See [Installation across Firmware Updates](#installation-across-firmware-updates) and fabianishere/udm-iptv#120.

If you experience any issues while setting up the service, please visit the [Troubleshooting](#troubleshooting) section.

### Installation across Firmware Updates

A firmware update replaces the read-only layer of the root overlay and discards the writable layer below `/usr`, which removes `udm-iptv` and its service unit. `/etc` and `/data` survive. Your answers and your configuration are copied to `/data/udm-iptv` after every successful configuration, and the installer leaves a copy of the package there as well.

`udm-iptv-restore.service` is installed in `/etc/systemd/system` and survives as well. On the first boot after an update it finds the daemon gone, checks the saved package against its saved SHA-256 checksum, waits for UniFi OS to finish reinstalling its own packages, and installs the saved copy. No remote installer is downloaded or executed. Recovery fails closed if the package or checksum is missing, malformed or mismatched; reinstall manually using a trusted package and checksum in that case. Existing installations without a saved checksum need a verified reinstall before their next firmware update. `persist` refreshes configuration and the helper, but deliberately does not bless an unchecked package by generating a checksum.

After installation, recovery enables and starts the service without restarting an instance already started by package configuration. It reuses the installed installer's health-check functions in source-only mode, without invoking installation logic. Recovery reports success only once the unit is enabled, its main process is a recognized proxy, and the process and restart count remain stable during observation. A readiness timeout or instability fails recovery with diagnostics. This checks runtime readiness, not successful multicast delivery: verify live television, channel switching and sustained playback separately.

The saved directory is root-owned with mode `0700`. Its package checksum detects corruption, not malicious replacement by root, and is not a publisher signature. The recovery service still needs root for APT/dpkg, maintainer scripts and service activation; an unprivileged user cannot perform these operations. Its capability bounding set excludes network administration, raw sockets and system administration, and it uses `NoNewPrivileges`, a private temporary directory and systemd protection for homes, kernel settings/modules and control groups. Package-manager waits inspect kernel lock records without requiring process-tracing privileges. Package dependencies may still be fetched by APT if unavailable locally; the saved IPTV package itself needs no network access.

The same restore runs on demand and does nothing while the service is running, so it is also safe to schedule from another always-on host:

```sh
ssh unifi /data/udm-iptv/udm-iptv-restore
```

`udm-iptv restore` is the same thing for as long as the package is installed, and `udm-iptv persist` refreshes the saved copy, which is only useful if you edit `/etc/udm-iptv.conf` by hand instead of using `udm-iptv configure`.

Before a firmware update, run `udm-iptv restore --check` as root. Unlike ordinary restore, this checks the saved package even while IPTV is running, without installing packages or restarting services. It checks local recovery integrity, not publisher provenance or future firmware compatibility. If an older installation has no checksum, do not generate one from its unchecked cache: force a verified reinstall of the intended release using the reviewed installer, then repeat the readiness check. Back up your configuration before migration; neither `persist` nor the readiness check performs a reinstall.

Migration requires a published package containing these fixes, or a separately reviewed local build with a trusted checksum. Do not reinstall an older vulnerable release merely because its signature is valid. Once a fixed release is available, run the reviewed installer with `UDM_IPTV_FORCE=true UDM_IPTV_VERSION='<fixed-release-version>'`, then run `udm-iptv restore --check`. This also refreshes the packaged recovery helper and hardened unit; no connected gateway is upgraded automatically by these repository changes.

The restore reads the following environment variables:

| Variable                 | Description                                                                               |
| ------------------------ | ----------------------------------------------------------------------------------------- |
| UDM_IPTV_STATE_DIR       | Directory holding the saved answers, configuration and package (default `/data/udm-iptv`) |
| UDM_IPTV_LOCK_TIMEOUT    | Seconds to wait for the package manager to free the dpkg lock (default `1800`)            |
| UDM_IPTV_SYSTEMD_TIMEOUT | Seconds to retry service activation while systemd reloads (default `60`)                  |
| UDM_IPTV_SERVICE_START_TIMEOUT_SECONDS | Seconds to wait for the proxy to become ready (default `30`)               |
| UDM_IPTV_SERVICE_STABILITY_SECONDS | Seconds to observe the ready proxy for instability (default `6`)               |

`udm-iptv-restore.service` runs `/data/udm-iptv/udm-iptv-restore` by its literal path, so a different `UDM_IPTV_STATE_DIR` needs the unit adjusted to match.

`UDM_IPTV_REPOSITORY`, `UDM_IPTV_BRANCH` and `UDM_IPTV_NETWORK_TIMEOUT` no longer affect recovery. Keep the state directory and all its parent directories under root control; do not put recovery state in a user-writable location.

### Configuration

You can modify the configuration of the service interactively as follows:

```sh
udm-iptv configure
```

See below for a reference of the available options to configure:

| Option                            | Description                                                                                                                                                           |
| --------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| IPTV_WAN_INTERFACE                | Interface on which IPTV traffic enters the router                                                                                                                     |
| IPTV_WAN_RANGES                   | IP ranges from which the IPTV traffic originates (separated by spaces)                                                                                                |
| IPTV_WAN_VLAN                     | ID of VLAN which carries IPTV traffic (use 0 if no VLAN is used)                                                                                                      |
| IPTV_WAN_DHCP                     | Boolean to indicate whether DHCP is enabled on the IPTV WAN (VLAN) interface                                                                                          |
| IPTV_WAN_DHCP_OPTIONS             | [DHCP options](https://busybox.net/downloads/BusyBox.html#udhcpc) to send when requesting an IP address                                                               |
| IPTV_WAN_RANGES_GW_DEST           | Boolean to route only IPTV_WAN_RANGES via the DHCP Router option instead of a default route (ignored when DHCP sends static routes)                                   |
| IPTV_WAN_STATIC_IP                | Static IP address to assign to the IPTV WAN (VLAN) interface (if DHCP is disabled)                                                                                    |
| IPTV_WAN_MAC                      | Custom MAC address to assign to the IPTV WAN VLAN interface                                                                                                           |
| IPTV_LAN_INTERFACES               | Interfaces on which IPTV should be made available                                                                                                                     |
| IPTV_IGMPPROXY_DEBUG              | Enable debugging for igmpproxy                                                                                                                                        |
| IPTV_IGMPPROXY_DISABLE_QUICKLEAVE | Boolean to disable the quickleave feature for the IGMP Proxy. Set this to true unless exactly one IPTV decoder is connected. Supported by both improxy and igmpproxy. |

The configuration is written to `/etc/udm-iptv.conf` (within UniFi OS).

### Upgrading

Use the following command to upgrade `udm-iptv`:

```sh
udm-iptv upgrade
```

By default this resolves and installs the latest published release. The command also accepts an explicit release, package, pull request or workflow run:

```sh
udm-iptv upgrade --version 4.3.2
udm-iptv upgrade --prerelease
udm-iptv upgrade --package /path/to/udm-iptv.deb --sha256 TRUSTED_64_DIGIT_SHA256
udm-iptv upgrade --pr kjanat/udm-iptv#123 --token-file /tmp/.ghtok
udm-iptv upgrade --run latest --token-file /tmp/.ghtok
```

An upgrade stops before downloading when the selected release is already installed. Use `udm-iptv upgrade --force` to download and reinstall it anyway.

Before any package inspection or APT operation, the installer verifies SHA-256. Releases use the selected asset's `digest` from GitHub's HTTPS API (requires `jq`); Actions downloads use the archive digest from that API before extraction. A missing digest fails closed unless an explicit trusted package checksum is supplied for a release. Every release install also verifies its GitHub attestation using the exact expected repository, `.github/workflows/release.yml` certificate identity, selected tag ref, GitHub Actions OIDC issuer and SLSA provenance predicate, and rejects self-hosted builders. A missing verifier, old CLI, unavailable attestation or failed policy stops installation; supplying `--sha256` does not bypass this release policy. The release workflow checks its own attestations with the same policy before publication.

Attestations verify the package's recorded build origin, not whether that code is safe. SHA-256 alone checks integrity against expected bytes and is not independent publisher authentication. PR/run artifacts are not release-attested; those explicit development installs retain archive-integrity verification and print a warning that their workflow/code must be trusted.

Explicit package URLs/local files require `--sha256` (or `UDM_IPTV_SHA256` for direct `install.sh` use) and deliberately use that independently obtained checksum as the trust anchor, with a warning that release attestation was not checked. This supports reviewed local builds and gateways without `gh`. For a published package, first verify it on a separate trusted machine with an up-to-date `gh`, using the expected repository, workflow and release tag. For example, this prints a checksum **only if** provenance verification succeeds:

```sh
gh attestation verify ./udm-iptv_4.3.2_all.deb \
    --hostname github.com --repo kjanat/udm-iptv \
    --cert-identity 'https://github.com/kjanat/udm-iptv/.github/workflows/release.yml@refs/tags/v4.3.2' \
    --source-ref refs/tags/v4.3.2 \
    --cert-oidc-issuer https://token.actions.githubusercontent.com \
    --predicate-type https://slsa.dev/provenance/v1 \
    --deny-self-hosted-runners &&
    sha256sum ./udm-iptv_4.3.2_all.deb
```

Replace the example package/tag with the intended fixed release, then transfer those same verified bytes and the resulting checksum to the gateway. Do not calculate a checksum from an unverified download and call it authentication. Offline firmware recovery rechecks the root-protected cached package/checksum and does not need `gh` or network access for provenance lookup.

Run `udm-iptv upgrade --help` for the complete option list. Firmware restoration always uses the saved package and never upgrades automatically; this keeps a firmware update separate from a package update.

If that command does not exist, please re-run the installation script.

If the packaged installer is missing, `upgrade` stops rather than downloading a script. `--branch` is no longer supported; use the reviewed, commit-pinned bootstrap procedure for a manual reinstall.

### Removal

To fully remove an `udm-iptv` installation from your UniFi device, run the follow command:

```sh
udm-iptv uninstall
```

Or to remove the package but keep the configuration and answers, run:

```sh
udm-iptv uninstall --keep-data
```

## Troubleshooting

Below is a non-exhaustive list of issues that might occur while getting IPTV to run on your UniFi device, as well as troubleshooting steps. Please check these instructions before opening a discussion.

1. **Check if your IPTV receiver is on the right VLAN**\
   Your IPTV receiver might not be VLAN to which the IPTV traffic is forwarded.
2. **Check if IPTV traffic is forwarded to the right VLAN**\
   Make sure that you have configured `IPTV_LAN_INTERFACES` correctly to forward to right interfaces (e.g., `br4` for VLAN 4).
3. **If you have more than one IPTV decoder, disable the quickleave feature**\
   Quickleave can be enabled for improxy (the default IGMP proxy) and igmpproxy. If you have multiple IPTV decoders, quickleave will stop a stream for all decoders when just one decoder changes to a different stream.
4. **Check if your kernel supports multicast routing**\
   If `MRT_INIT failed; Errno(92): Protocol not available` appears in diagnostics, your kernel does not support multicast routing.
5. **Check if your issue has been reported already**\
   Use the GitHub search functionality to check if your issue has already been reported before.

### Getting Help or Reporting an Issue

If your issues persist, you may seek help on our [Discussions](https://github.com/kjanat/udm-iptv/discussions) page. Please keep [GitHub Issues](https://github.com/kjanat/udm-iptv/issues) only for bugs or feature requests related to the project (no configuration-related issues).

When opening a discussion or reporting an issue, **please share the name of your ISP as well as the diagnostics reported by the diagnostic tool**:

```sh
udm-iptv diagnose
```

The report includes the installed package and firmware versions, network state, NAT counters, multicast routes, relevant systemd unit state and restart counters, and logs from the current boot. A failed installation prints the same report automatically.

The report is designed for public sharing. Addresses assigned to the device, private and link-local addresses, IPv6 addresses, multicast group addresses, MAC addresses and the router hostname are redacted. Packet payloads, serial numbers, credentials and exact DHCP option values are not collected. Public provider source addresses and route prefixes remain visible because those are needed to diagnose IPTV routing. Always review a report before posting it.

For intermittent freezes or channel-switching failures, start a bounded capture before watching television:

```sh
udm-iptv diagnose --capture 2h
```

The command returns immediately. The capture continues after the SSH session is closed and stops automatically after the requested duration, with a maximum of 24 hours. By default it writes two mode-`0600` files under `/tmp`: readable plain text for people and JSON Lines for structured analysis. JSON Lines is the canonical event stream and remains parseable when a capture is interrupted. Neither file contains an unsanitized copy of the collected data.

Select an output format or amount of detail when needed:

```sh
udm-iptv diagnose --format json
udm-iptv diagnose --capture 30m --format text
udm-iptv diagnose --capture 15m --verbosity debug
```

`summary` records package, configuration and service health once per minute; `normal` adds routes, NAT, multicast state and bounded service logs with samples every 15 seconds; `debug` adds the generated proxy configuration, retains more sanitized log messages and samples every five seconds. Run `udm-iptv diagnose --help` for the complete option list.

## Contributing

Questions, suggestions and contributions are welcome and appreciated! You can contribute in various meaningful ways:

- Report a bug through [GitHub issues](https://github.com/kjanat/udm-iptv/issues).
- Contribute improvements to the documentation (e.g., configuration for other ISPs).
- Help answer questions on our [Discussions](https://github.com/kjanat/udm-iptv/discussions) page.

## License

The code is released under the GPLv2 license. See [COPYING.txt](/COPYING.txt).

<!-- markdownlint-disable-file line-length no-inline-html -->
