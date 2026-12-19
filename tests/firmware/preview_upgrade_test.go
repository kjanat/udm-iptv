//go:build linux && firmware

package firmware_test

import (
	"strings"
	"testing"
)

var previewPackage = publishedPackage{
	tag:      "v5.0.0-preview.13",
	asset:    "udm-iptv-arm64.deb",
	sha256:   "aa0bd477ad81159fcd870f47ba9cc6d9a97e8871ce7175c0db8c590075492327",
	maxBytes: 16 << 20,
}

// Preview users upgrade through the published preview's updater, which hands
// the downloaded package to apt-get install. The preview saved reporting as on
// without a consent answer, and the upgraded service must load it as off.
func TestFirmwarePreviewPackageUpgrade(t *testing.T) {
	from, _ := firmwareImages(t)
	packagePath := downloadPublishedPackage(t, previewPackage)
	h := newFirmwareHarness(t)
	h.requirePersistenceContract(from)
	name := h.id + "-preview-upgrade"
	h.bootWith(name, from, "none", false, true)
	h.docker("cp", packagePath, name+":/root/preview.deb")
	h.inside(name, "dpkg-deb", "-x", "/root/preview.deb", "/run/preview")
	h.inside(name, "/run/preview"+binary, "configure", "set", "--profile", "kpn",
		"--wan-interface", "eth8", "--lan-interface", "br0", "--telemetry=true")
	h.aptInstall(name, "/root/preview.deb")
	h.requirePreviewService(name)
	h.retainEvidence(name, "preview-before-upgrade")

	h.aptInstall(name, "/package.deb")
	h.assertPackageConfigured(name)
	h.healthy(name)
	version := strings.TrimSpace(h.inside(name, binary, "version"))
	h.assertPackageRecord(name, version)
	h.assertPreviewUpgrade(name)
	saved := h.readConfig(name)
	h.reboot(name)
	h.healthy(name)
	h.assertConfig(name, saved)
	h.assertPackageRecord(name, version)
	h.assertPreviewUpgrade(name)
}

func (h *firmwareHarness) requirePreviewService(name string) {
	h.t.Helper()
	h.inside(name, "sh", "-ec", `test "$(dpkg-query -W -f='${Version}' udm-iptv)" = 5.0.0~preview.13
test "$(`+binary+` version)" = 5.0.0-preview.13
grep -q '"enabled": *true' /data/udm-iptv/config.json
if grep -q '"consent"' /data/udm-iptv/config.json; then exit 1; fi
for n in $(seq 1 60); do
 if systemctl is-active --quiet udm-iptv.service &&
    ip -4 address show dev iptv | grep -q 'inet 10\.207\.64\.'; then
  exit 0
 fi
 sleep 1
done
exit 1`)
	h.assertNATChain(name, "iptv", kpnDestinations)
}

func (h *firmwareHarness) assertPreviewUpgrade(name string) {
	h.t.Helper()
	h.assertSettings(name, map[string]string{
		"profile": "kpn", "wan-interface": "eth8", "lan-interface": "br0", "dhcp": "true", "telemetry": "false",
	})
	h.assertLease(name)
}
