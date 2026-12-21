package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kjanat/udm-iptv/internal/atomicfile"
	"github.com/kjanat/udm-iptv/internal/filemode"
)

func withPorts(value Config) Config {
	value.WAN.Interface = "eth8"
	value.LAN.Interfaces = []string{"br0"}

	return value
}

func TestSaveLoadRoundTrip(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state", "config.json")
	// A provider config exercises every omitempty slice on the way out.
	want := withPorts(DefaultKPN())
	want.WAN.DHCPRoutes = RoutesAllowDefault
	want.Proxy.SourceRanges = []string{"195.121.0.0/16"}
	if err := Save(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip mismatch:\n got: %#v\nwant: %#v", got, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != filemode.PrivateFile {
		t.Fatalf("config mode = %o, want %o", info.Mode().Perm(), filemode.PrivateFile)
	}
	directory, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if directory.Mode().Perm() != filemode.PrivateDir {
		t.Fatalf("configuration directory mode = %o, want %o", directory.Mode().Perm(), filemode.PrivateDir)
	}
}

func TestImportLegacyDoesNotExecuteShell(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	marker := filepath.Join(directory, "executed")
	legacy := filepath.Join(directory, "udm-iptv.conf")
	content := `IPTV_WAN_INTERFACE="eth8"
IPTV_WAN_VLAN="4"
IPTV_WAN_RANGES="213.75.0.0/16 195.121.0.0/16"
IPTV_LAN_INTERFACES="br0"
IPTV_IGMPPROXY_PROGRAM="improxy"
IPTV_IGMPPROXY_IGMP_VERSION="3"
MALICIOUS="$(touch ` + marker + `)"
`
	if err := atomicfile.Write(legacy, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	value, err := ImportLegacy(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if value.Profile != "legacy" || value.WAN.Interface != "eth8" {
		t.Fatalf("unexpected import: %#v", value)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("legacy import executed shell content")
	}
}

func TestProfilesValidate(t *testing.T) {
	t.Parallel()
	for _, profile := range Profiles() {
		if profile.ID == "custom" {
			continue
		}
		err := profile.Config.validateProfile()
		if err != nil {
			t.Errorf("profile %s: %v", profile.ID, err)
		}
		if err := withPorts(profile.Config).Validate(); err != nil {
			t.Errorf("profile %s on a console: %v", profile.ID, err)
		}
	}
}

func TestValidateWANAddressing(t *testing.T) {
	t.Parallel()
	base := withPorts(Default())
	base.WAN.VLANMAC = "00:11:22:33:44:55"
	if err := base.Validate(); err != nil {
		t.Fatalf("six-byte MAC rejected: %v", err)
	}
	eui64 := base
	eui64.WAN.VLANMAC = "00:11:22:33:44:55:66:77"
	if err := eui64.Validate(); !errors.Is(err, errVLANMAC) {
		t.Fatalf("eight-byte MAC accepted: %v", err)
	}
	both := withPorts(Default())
	both.WAN.DHCP = true
	both.WAN.StaticAddress = "192.0.2.10/24"
	if err := both.Validate(); !errors.Is(err, errDHCPWithStatic) {
		t.Fatalf("DHCP with a static address accepted: %v", err)
	}
	NormalizeAddressing(&both)
	if both.WAN.StaticAddress != "" {
		t.Fatalf("static address survived normalization: %q", both.WAN.StaticAddress)
	}
	if err := both.Validate(); err != nil {
		t.Fatalf("normalized configuration rejected: %v", err)
	}
}

func TestValidateVLANMAC(t *testing.T) {
	t.Parallel()
	for _, address := range []string{"ff:ff:ff:ff:ff:ff", "01:00:5e:00:00:01", "00:00:00:00:00:00", "00:11:22:33:44:55:66:77", "invalid"} {
		t.Run(address, func(t *testing.T) {
			value := withPorts(DefaultKPN())
			value.WAN.VLANMAC = address
			if err := value.Validate(); !errors.Is(err, errVLANMAC) {
				t.Fatalf("invalid MAC %q: got %v", address, err)
			}
			if err := Save(filepath.Join(t.TempDir(), "config.json"), value); !errors.Is(err, errVLANMAC) {
				t.Fatalf("saved invalid MAC %q: %v", address, err)
			}
		})
	}
	for _, address := range []string{"", "00:11:22:33:44:55", "02:11:22:33:44:55"} {
		value := withPorts(DefaultKPN())
		value.WAN.VLANMAC = address
		if err := value.Validate(); err != nil {
			t.Errorf("valid MAC %q rejected: %v", address, err)
		}
	}
}

func TestValidateVLANParentCollision(t *testing.T) {
	t.Parallel()
	value := withPorts(DefaultKPN())
	value.WAN.VLANInterface = value.WAN.Interface
	if err := value.Validate(); !errors.Is(err, errVLANIsParent) {
		t.Fatalf("VLAN named after its parent accepted: %v", err)
	}
	if err := Save(filepath.Join(t.TempDir(), "config.json"), value); !errors.Is(err, errVLANIsParent) {
		t.Fatalf("saved colliding VLAN: %v", err)
	}
	value.WAN.VLAN = 0
	if err := value.Validate(); err != nil {
		t.Fatalf("unused VLAN name rejected for untagged WAN: %v", err)
	}
	value.WAN.VLAN, value.WAN.VLANInterface = 4, "iptv"
	if err := value.Validate(); err != nil {
		t.Fatalf("distinct VLAN name rejected: %v", err)
	}
}

func TestNormalizeProxyPinsIgmpproxyToIGMPv2(t *testing.T) {
	t.Parallel()
	value := withPorts(Default())
	value.Proxy.Program, value.Proxy.IGMPVersion = ProxyIgmpproxy, DefaultIGMPVersion
	NormalizeProxy(&value)
	if value.Proxy.IGMPVersion != IgmpproxyIGMPVersion {
		t.Fatalf("igmpproxy keeps IGMPv%d", value.Proxy.IGMPVersion)
	}
	value.Proxy.Program, value.Proxy.IGMPVersion = ProxyImproxy, DefaultIGMPVersion
	NormalizeProxy(&value)
	if value.Proxy.IGMPVersion != DefaultIGMPVersion {
		t.Fatalf("improxy lost IGMPv%d", DefaultIGMPVersion)
	}
}

func TestValidateRejectsTheUplinkAsLAN(t *testing.T) {
	t.Parallel()
	untagged := withPorts(Default())
	untagged.WAN.Interface, untagged.WAN.VLAN = "br0", 0
	if err := untagged.Validate(); !errors.Is(err, errLANIsUplink) {
		t.Fatalf("untagged uplink accepted as LAN: %v", err)
	}
	tagged := withPorts(Default())
	tagged.WAN.VLAN, tagged.WAN.VLANInterface = 4, "iptv"
	tagged.LAN.Interfaces = []string{"br0", "iptv"}
	if err := tagged.Validate(); !errors.Is(err, errLANIsUplink) {
		t.Fatalf("VLAN uplink accepted as LAN: %v", err)
	}
	parent := withPorts(Default())
	parent.WAN.VLAN, parent.WAN.VLANInterface = 4, "iptv"
	parent.LAN.Interfaces = []string{"eth8"}
	if err := parent.Validate(); err != nil {
		t.Fatalf("VLAN parent rejected as LAN: %v", err)
	}
	if err := tagged.validateProfile(); !errors.Is(err, errLANIsUplink) {
		t.Fatalf("profile check accepted the uplink as LAN: %v", err)
	}
}

func TestImportLegacyInfersExactProviderProfile(t *testing.T) {
	t.Parallel()
	legacy := filepath.Join(t.TempDir(), "udm-iptv.conf")
	content := `IPTV_WAN_INTERFACE="eth8"
IPTV_WAN_VLAN="4"
IPTV_WAN_VLAN_INTERFACE="iptv"
IPTV_WAN_RANGES="213.75.0.0/16 217.166.0.0/16 195.121.0.0/16"
IPTV_WAN_DHCP_OPTIONS="-O staticroutes -V IPTV_RG"
IPTV_LAN_INTERFACES="br0"
IPTV_IGMPPROXY_PROGRAM="improxy"
IPTV_IGMPPROXY_IGMP_VERSION="3"
`
	if err := atomicfile.Write(legacy, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	value, err := ImportLegacy(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if value.Profile != "kpn" {
		t.Fatalf("profile = %q, want kpn", value.Profile)
	}
}

func TestEveryLegacyProviderSignatureIsUnique(t *testing.T) {
	t.Parallel()
	for _, profile := range Profiles() {
		if profile.ID == "custom" {
			continue
		}
		legacy := profile.Config
		legacy.WAN.NATDestinations = append([]string(nil), profile.Config.Proxy.SourceRanges...)
		got, found := InferLegacyProfile(legacy)
		if !found || got != profile.ID {
			t.Errorf("profile %q inferred as %q (found %v)", profile.ID, got, found)
		}
	}
}

func TestProfilesPreserveLegacyProxySourcesWithoutNATingMulticast(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"bt", "init7", "magentatv", "meo", "swisscom", "telenor"} {
		profile, found := ProfileByID(id)
		if !found {
			t.Fatalf("profile %q is missing", id)
		}
		if len(profile.Config.Proxy.SourceRanges) == 0 {
			t.Errorf("profile %q has no proxy source ranges", id)
		}
		for _, destination := range profile.Config.WAN.NATDestinations {
			if destination == "224.0.0.0/4" || destination == "224.0.0.0/8" || destination == "233.50.230.0/24" || destination == "239.77.0.0/16" {
				t.Errorf("profile %q NATs multicast destination %q", id, destination)
			}
		}
	}
}

func TestMagentaTVDoesNotRunDHCPOnPPPInterface(t *testing.T) {
	t.Parallel()
	profile, found := ProfileByID("magentatv")
	if !found {
		t.Fatal("magentatv profile is missing")
	}
	if profile.Config.WAN.Interface != "ppp0" || profile.Config.WAN.DHCP {
		t.Fatalf("unexpected MagentaTV WAN configuration: %#v", profile.Config.WAN)
	}
}

func TestNATAndProxyRangesAreIndependent(t *testing.T) {
	t.Parallel()
	// A provider config starts with both lists populated, so this proves they
	// are separate storage rather than comparing against an empty slice.
	value := DefaultKPN()
	if len(value.WAN.NATDestinations) == 0 || len(value.Proxy.SourceRanges) == 0 {
		t.Fatal("provider profile lost its prefixes")
	}
	value.Proxy.SourceRanges = []string{"198.51.100.0/24"}
	if reflect.DeepEqual(value.WAN.NATDestinations, value.Proxy.SourceRanges) {
		t.Fatal("NAT destinations and proxy sources must be independent")
	}
}

func TestImportLegacyNormalizesHostDestinations(t *testing.T) {
	t.Parallel()
	legacy := filepath.Join(t.TempDir(), "udm-iptv.conf")
	content := `IPTV_WAN_INTERFACE="eth8"
IPTV_WAN_VLAN="0"
IPTV_WAN_DHCP="false"
IPTV_WAN_DHCP_OPTIONS=""
IPTV_WAN_RANGES="224.0.0.0/4 93.91.111.0/24 148.122.7.125"
IPTV_LAN_INTERFACES="br0"
IPTV_IGMPPROXY_PROGRAM="improxy"
IPTV_IGMPPROXY_IGMP_VERSION="3"
`
	if err := atomicfile.Write(legacy, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	value, err := ImportLegacy(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if got := value.WAN.NATDestinations[1]; got != "148.122.7.125/32" {
		t.Fatalf("normalized destination = %q", got)
	}
	if value.Profile != "telenor" {
		t.Fatalf("profile = %q, want telenor", value.Profile)
	}
	if !slices.Equal(value.Proxy.SourceRanges, []string{"93.91.111.0/24", "148.122.7.125/32"}) {
		t.Fatalf("Telenor proxy sources = %q", value.Proxy.SourceRanges)
	}
	if slices.Contains(value.Proxy.SourceRanges, "224.0.0.0/4") {
		t.Fatalf("a multicast group survived as a proxy source: %q", value.Proxy.SourceRanges)
	}
}

func TestImportLegacyPreservesDefaultRouteFallback(t *testing.T) {
	t.Parallel()
	for name, noGateway := range map[string]string{"default": "", "explicit opt-out": "eth8"} {
		t.Run(name, func(t *testing.T) {
			legacy := filepath.Join(t.TempDir(), "udm-iptv.conf")
			content := `IPTV_WAN_INTERFACE="eth8"
IPTV_WAN_VLAN="4"
IPTV_WAN_DHCP="true"
IPTV_WAN_RANGES="213.75.0.0/16"
IPTV_LAN_INTERFACES="br0"
IPTV_IGMPPROXY_PROGRAM="improxy"
IPTV_IGMPPROXY_IGMP_VERSION="3"
NO_GATEWAY="` + noGateway + `"
`
			if err := atomicfile.Write(legacy, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			value, err := ImportLegacy(legacy)
			if err != nil {
				t.Fatal(err)
			}
			want := RoutesAllowDefault
			if noGateway != "" {
				want = RoutesNone
			}
			if value.WAN.DHCPRoutes != want {
				t.Fatalf("dhcpRoutes = %q for NO_GATEWAY=%q, want %q", value.WAN.DHCPRoutes, noGateway, want)
			}
		})
	}
}

func TestImportLegacyPreservesLANSourceRanges(t *testing.T) {
	t.Parallel()
	legacy := filepath.Join(t.TempDir(), "udm-iptv.conf")
	content := `IPTV_WAN_INTERFACE="eth8"
IPTV_WAN_VLAN="4"
IPTV_WAN_RANGES="213.75.0.0/16 217.166.0.0/16 195.121.0.0/16"
IPTV_LAN_RANGES="192.0.2.10 198.51.100.0/24 192.0.2.10/32"
IPTV_LAN_INTERFACES="br0"
IPTV_IGMPPROXY_PROGRAM="igmpproxy"
IPTV_IGMPPROXY_IGMP_VERSION="3"
`
	if err := atomicfile.Write(legacy, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	value, err := ImportLegacy(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if value.Profile != "kpn" {
		t.Fatalf("profile = %q, want kpn", value.Profile)
	}
	for _, source := range []string{"213.75.0.0/16", "192.0.2.10/32", "198.51.100.0/24"} {
		if !slices.Contains(value.Proxy.SourceRanges, source) {
			t.Errorf("proxy sources %q do not contain %q", value.Proxy.SourceRanges, source)
		}
	}
	if count := len(value.Proxy.SourceRanges); count != 5 {
		t.Fatalf("proxy sources contain duplicates: %q", value.Proxy.SourceRanges)
	}
}

func TestImportLegacyAcceptsSingleQuotedAssignments(t *testing.T) {
	t.Parallel()
	legacy := filepath.Join(t.TempDir(), "udm-iptv.conf")
	content := `IPTV_WAN_INTERFACE='eth8'
IPTV_WAN_VLAN='4'
IPTV_WAN_VLAN_INTERFACE='iptv'
IPTV_WAN_RANGES='213.75.0.0/16 217.166.0.0/16 195.121.0.0/16'
IPTV_WAN_DHCP_OPTIONS='-O staticroutes -V IPTV_RG'
IPTV_LAN_INTERFACES='br0'
IPTV_IGMPPROXY_PROGRAM='improxy'
IPTV_IGMPPROXY_IGMP_VERSION='3'
`
	if err := atomicfile.Write(legacy, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	value, err := ImportLegacy(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if value.WAN.Interface != "eth8" || value.WAN.VLANInterface != "iptv" || value.WAN.VLAN != 4 {
		t.Fatalf("single-quoted import: %#v", value.WAN)
	}
	if !slices.Equal(value.WAN.DHCPOptions, []string{"-O", "staticroutes", "-V", "IPTV_RG"}) {
		t.Fatalf("DHCP options = %q", value.WAN.DHCPOptions)
	}
	if value.Profile != "kpn" {
		t.Fatalf("profile = %q, want kpn", value.Profile)
	}
}

func TestImportV4ConfigurationWrittenWithSystemdEnvironmentFileSyntax(t *testing.T) {
	t.Parallel()
	value := importLegacyString(t, "# udm-iptv\r\n"+
		"IPTV_WAN_INTERFACE = eth8\r\n"+
		"IPTV_WAN_VLAN=\"4\"\r\n"+
		"IPTV_WAN_RANGES=198.51.100.0/24 203.0.113.0/24\r\n"+
		"IPTV_LAN_INTERFACES=br0\r\n"+
		"export IPTV_IGMPPROXY_PROGRAM=improxy\r\n"+
		"IPTV_WAN_DHCP_OPTIONS=\"-V IPTV#RG\" # vendor\r\n")
	if value.WAN.Interface != "eth8" || value.WAN.VLAN != 4 || !slices.Equal(value.LAN.Interfaces, []string{"br0"}) {
		t.Fatalf("WAN or LAN settings = %+v, %q", value.WAN, value.LAN.Interfaces)
	}
	if !slices.Equal(value.WAN.NATDestinations, []string{"198.51.100.0/24", "203.0.113.0/24"}) {
		t.Fatalf("NAT destinations = %q", value.WAN.NATDestinations)
	}
	if value.Proxy.Program != ProxyIgmpproxy {
		t.Fatalf("proxy = %q, want the igmpproxy default for an export line", value.Proxy.Program)
	}
	if !slices.Equal(value.WAN.DHCPOptions, []string{"-V", "IPTV#RG#", "vendor"}) {
		t.Fatalf("DHCP options = %q", value.WAN.DHCPOptions)
	}
}

func TestImportV4ConfigurationReadsVLANNumberWithSurroundingWhitespace(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]int{
		`"4 "`:    4,
		`" 4"`:    4,
		"\"\t4\"": 4,
		`"+4"`:    4,
		`"04"`:    4,
		`""`:      legacyVLAN,
		`"  "`:    legacyVLAN,
	} {
		value := importLegacyString(t, "IPTV_WAN_INTERFACE=eth8\nIPTV_WAN_VLAN="+raw+"\nIPTV_WAN_RANGES=213.75.0.0/16\nIPTV_LAN_INTERFACES=br0\n")
		if value.WAN.VLAN != want {
			t.Errorf("IPTV_WAN_VLAN=%s imported VLAN %d, want %d", raw, value.WAN.VLAN, want)
		}
	}
}

func TestImportV4ConfigurationRejectsVLANThatIsNotAWholeNumber(t *testing.T) {
	t.Parallel()
	for line, raw := range map[string]string{
		`"four"`:               "four",
		`4x`:                   "4x",
		`'0x4'`:                "0x4",
		`4 4`:                  "4 4",
		`4 # IPTV VLAN`:        "4 # IPTV VLAN",
		`99999999999999999999`: "99999999999999999999",
	} {
		path := filepath.Join(t.TempDir(), "udm-iptv.conf")
		content := "IPTV_WAN_INTERFACE=eth8\nIPTV_WAN_VLAN=" + line + "\nIPTV_WAN_RANGES=213.75.0.0/16\n"
		if err := atomicfile.Write(path, []byte(content), filemode.PrivateFile); err != nil {
			t.Fatal(err)
		}
		_, err := ImportLegacy(path)
		if !errors.Is(err, errV4ShellValueIsNotAWholeNumber) {
			t.Errorf("IPTV_WAN_VLAN=%s: error = %v, want %v", line, err, errV4ShellValueIsNotAWholeNumber)
			continue
		}
		if want := `IPTV_WAN_VLAN="` + raw + `"`; !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %s", err, want)
		}
	}
}

func TestParseV4ConfigurationLikeSystemd247EnvironmentFile(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, text string
		want       map[string]string
	}{
		{"unquoted value with inner whitespace", "IPTV_X=a  b \t\n", map[string]string{"IPTV_X": "a  b"}},
		{"whitespace around the equals sign", " \tIPTV_X \t= \t v\n", map[string]string{"IPTV_X": "v"}},
		{"CRLF line endings", "IPTV_A=a\r\nIPTV_B=\"b\"\r\nIPTV_C='c'\r\n", map[string]string{"IPTV_A": "a", "IPTV_B": "b", "IPTV_C": "c"}},
		{"carriage return ends a line", "IPTV_A=a\rIPTV_B=b", map[string]string{"IPTV_A": "a", "IPTV_B": "b"}},
		{"export makes an invalid name", "export IPTV_X=1\nexport\tIPTV_Y=2\nIPTV_Z=3\n", map[string]string{"IPTV_Z": "3"}},
		{"invalid names", "IPTV_X Y=1\nIPTV-X=2\n9IPTV=3\n=IPTV_X=4\n", map[string]string{}},
		{"hash after a value", "IPTV_A=4 # c\nIPTV_B=\"a # b\" # c\nIPTV_C=#v\nIPTV_D=a\\ #b\n", map[string]string{"IPTV_A": "4 # c", "IPTV_B": "a # b# c", "IPTV_C": "#v", "IPTV_D": "a #b"}},
		{"hash and semicolon comment lines", "# c\n  \x3b c\n\x3bIPTV_X=1\n\t#IPTV_Y=2\nIPTV_Z=3\n", map[string]string{"IPTV_Z": "3"}},
		{"backslash continues a comment", "# c \\\nIPTV_X=1\n#\\\\\nIPTV_Y=2\n", map[string]string{"IPTV_Y": "2"}},
		{"quoted segments join", `IPTV_X="a" 'b'  c`, map[string]string{"IPTV_X": "abc"}},
		{"quotes inside an unquoted value", `IPTV_X=a"b"'c'`, map[string]string{"IPTV_X": `a"b"'c'`}},
		{"double-quoted escapes", "IPTV_X=\"\\$\\`\\\"\\\\\\n\"", map[string]string{"IPTV_X": "$`\"\\\\n"}},
		{"double-quoted continuation", "IPTV_X=\"a\\\nb\"", map[string]string{"IPTV_X": "ab"}},
		{"single quotes are literal", `IPTV_X='a\$b\'`, map[string]string{"IPTV_X": `a\$b\`}},
		{"quoted newlines", "IPTV_X=\"a\nb\"\nIPTV_Y='c\nd'\n", map[string]string{"IPTV_X": "a\nb", "IPTV_Y": "c\nd"}},
		{"unquoted escapes", `IPTV_X=a\$b\ `, map[string]string{"IPTV_X": "a$b "}},
		{"unquoted continuation", "IPTV_X=a\\\nb\nIPTV_Y=c\\\r\nd\n", map[string]string{"IPTV_X": "ab", "IPTV_Y": "c"}},
		{"backslash at end of file", `IPTV_X=a\`, map[string]string{"IPTV_X": "a"}},
		{"backslash right after the equals sign", "IPTV_X=\\ a\nIPTV_Y=\\\nb\n", map[string]string{"IPTV_X": " a", "IPTV_Y": "b"}},
		{"double-quoted backslash at end of file", `IPTV_X="a\`, map[string]string{"IPTV_X": "a"}},
		{"unterminated quote runs to end of file", "IPTV_X=\"a\nIPTV_Y=b\n", map[string]string{"IPTV_X": "a\nIPTV_Y=b\n"}},
		{"unterminated single quote at end of file", "IPTV_X='a", map[string]string{"IPTV_X": "a"}},
		{"leading whitespace in a value", "IPTV_X=   v", map[string]string{"IPTV_X": "v"}},
		{"empty values", "IPTV_A=\nIPTV_B=\"\"\nIPTV_C=", map[string]string{"IPTV_A": "", "IPTV_B": "", "IPTV_C": ""}},
		{"lines without an equals sign", "IPTV_X\nIPTV_Y", map[string]string{}},
		{"later assignment wins", "IPTV_X=first\nIPTV_X=last\n", map[string]string{"IPTV_X": "last"}},
		{"other settings", "OTHER=\"$(touch marker)\"\nIPTV_X=1\n", map[string]string{"IPTV_X": "1"}},
		{"control characters drop the assignment", "IPTV_A=good\nIPTV_A=\"x\x01\"\nIPTV_B=\"t\tn\nok\"\nIPTV_C=\"c\\\r\"\nIPTV_D='d\re'\nIPTV_E=\"\x7f\"\n", map[string]string{"IPTV_B": "t\tn\nok"}},
		{"NUL ends the file", "IPTV_X=a\x00b\nIPTV_Y=c\n", map[string]string{"IPTV_X": "a"}},
		{"invalid UTF-8 outside assignments", "# \xff\nIPTV_\xff\nIPTV_X=é\n", map[string]string{"IPTV_X": "é"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			values, err := parseLegacyAssignments(test.text)
			if err != nil || !reflect.DeepEqual(values, test.want) {
				t.Fatalf("%q: got %q, %v, want %q", test.text, values, err, test.want)
			}
		})
	}
}

func TestParseV4ConfigurationRejectsInvalidUTF8LikeSystemd247(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"IPTV_X=\xff\n", "IPTV_\xff=1\n", "OTHER='\xc0\xaf'\n", "IPTV_X=\"\xed\xa0\x80\"\n", "IPTV_X=\uFFFE\n", "IPTV_X=\uFDD0\n", "IPTV_X=\U0010FFFF\n", "IPTV_X=\xff"} {
		if _, err := parseLegacyAssignments(text); !errors.Is(err, errV4EnvironmentFileHasInvalidUTF8) {
			t.Errorf("%q: error = %v, want %v", text, err, errV4EnvironmentFileHasInvalidUTF8)
		}
	}
}

func TestImportLegacyCustomSeparatesMulticastDestinations(t *testing.T) {
	t.Parallel()
	legacy := filepath.Join(t.TempDir(), "udm-iptv.conf")
	content := `IPTV_WAN_INTERFACE=eth8
IPTV_WAN_VLAN=4
IPTV_LAN_INTERFACES=br0
IPTV_WAN_RANGES="198.51.100.0/24 224.0.0.0/4"
IPTV_LAN_RANGES="192.0.2.10 239.1.2.3"
IPTV_IGMPPROXY_PROGRAM=igmpproxy
`
	if err := atomicfile.Write(legacy, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	value, err := ImportLegacy(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if value.Profile != "legacy" || !slices.Equal(value.Proxy.SourceRanges, []string{"198.51.100.0/24", "192.0.2.10/32"}) {
		t.Fatalf("custom source ranges = %+v", value)
	}
	if !slices.Equal(value.WAN.NATDestinations, []string{"198.51.100.0/24", "224.0.0.0/4"}) {
		t.Fatalf("multicast NAT destination lost: %q", value.WAN.NATDestinations)
	}
	if err := value.Validate(); err != nil {
		t.Fatalf("custom import is unusable: %v", err)
	}
}

func TestImportLegacyHonorsVLANGatewayOptOut(t *testing.T) {
	t.Parallel()
	for noGateway, want := range map[string]RoutePolicy{
		"iptv": RoutesNone, "eth8": RoutesNone, "": RoutesAllowDefault, "br0": RoutesAllowDefault,
	} {
		t.Run("NO_GATEWAY="+noGateway, func(t *testing.T) {
			legacy := filepath.Join(t.TempDir(), "udm-iptv.conf")
			content := `IPTV_WAN_INTERFACE="eth8"
IPTV_WAN_VLAN="4"
IPTV_WAN_VLAN_INTERFACE="iptv"
IPTV_WAN_DHCP="true"
IPTV_WAN_RANGES="213.75.0.0/16"
IPTV_STATIC_ROUTES="203.0.113.7 198.51.100.0/24"
IPTV_LAN_INTERFACES="br0"
IPTV_IGMPPROXY_PROGRAM="improxy"
IPTV_IGMPPROXY_IGMP_VERSION="3"
NO_GATEWAY="` + noGateway + `"
`
			if err := atomicfile.Write(legacy, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			value, err := ImportLegacy(legacy)
			if err != nil {
				t.Fatal(err)
			}
			if value.WAN.DHCPRoutes != want {
				t.Fatalf("dhcpRoutes = %q, want %q", value.WAN.DHCPRoutes, want)
			}
			if !slices.Equal(value.WAN.StaticRoutes, []string{"203.0.113.7/32", "198.51.100.0/24"}) {
				t.Fatalf("static routes = %q", value.WAN.StaticRoutes)
			}
		})
	}
}

func TestDecodeAcceptsLegacyAllowDefaultRoute(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, wan string
		want      RoutePolicy
	}{
		{"fallback allowed", `"allowDefaultRoute": true`, RoutesAllowDefault},
		{"fallback refused", `"allowDefaultRoute": false`, RoutesNoDefault},
		{"policy wins over the old key", `"allowDefaultRoute": true, "dhcpRoutes": "none"`, RoutesNone},
		{"neither key", `"vlan": 4`, RoutesNoDefault},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			data := []byte(`{"profile":"custom","wan":{"interface":"eth8","vlanInterface":"iptv",` + test.wan +
				`},"lan":{"interfaces":["br0"]},"proxy":{"program":"improxy","igmpVersion":3}}`)
			value, err := decodeConfig(data)
			if err != nil {
				t.Fatal(err)
			}
			if value.WAN.DHCPRoutes != test.want {
				t.Fatalf("dhcpRoutes = %q, want %q", value.WAN.DHCPRoutes, test.want)
			}
			if err := value.Validate(); err != nil {
				t.Fatalf("decoded configuration rejected: %v", err)
			}
		})
	}
}

const configurationFileWithEverySectionPresent = `{"profile":"custom",` +
	`"wan":{"interface":"eth8","vlan":4,"vlanInterface":"iptv","dhcp":true,"dhcpRoutes":"none"},` +
	`"lan":{"interfaces":["br0"]},` +
	`"proxy":{"program":"improxy","igmpVersion":3},` +
	`"telemetry":{"traceRate":1}}`

func writeConfigurationFileForTest(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := atomicfile.Write(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestLoadRejectsAnUnknownKeyInEverySectionAndNamesTheKeyAndTheFile(t *testing.T) {
	t.Parallel()
	if _, err := Load(writeConfigurationFileForTest(t, configurationFileWithEverySectionPresent)); err != nil {
		t.Fatalf("the configuration file without a misspelled key failed to load: %v", err)
	}
	for _, test := range []struct {
		section, sectionOpening, misspelledKeyAndValue, misspelledKey string
	}{
		{"top level", `{`, `"telemtry":{},`, "telemtry"},
		{"wan", `"wan":{`, `"dhcpRoute":"allow-default",`, "dhcpRoute"},
		{"wan", `"wan":{`, `"vlanInterfce":"iptv0",`, "vlanInterfce"},
		{"lan", `"lan":{`, `"interface":"br1",`, "interface"},
		{"proxy", `"proxy":{`, `"igmpVerson":2,`, "igmpVerson"},
		{"telemetry", `"telemetry":{`, `"tracingRate":0.5,`, "tracingRate"},
	} {
		t.Run(test.section+" "+test.misspelledKey, func(t *testing.T) {
			t.Parallel()
			contents := strings.Replace(configurationFileWithEverySectionPresent, test.sectionOpening, test.sectionOpening+test.misspelledKeyAndValue, 1)
			if contents == configurationFileWithEverySectionPresent {
				t.Fatalf("the test inserted no key after %s", test.sectionOpening)
			}
			path := writeConfigurationFileForTest(t, contents)
			_, err := Load(path)
			if err == nil {
				t.Fatalf("the configuration file with the misspelled key %q loaded without an error", test.misspelledKey)
			}
			if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), strconv.Quote(test.misspelledKey)) {
				t.Fatalf("the load error %q names the file or the misspelled key %q incompletely", err, test.misspelledKey)
			}
		})
	}
}

func TestLoadAcceptsTheFirstV5PreviewConfigurationFile(t *testing.T) {
	t.Parallel()
	path := writeConfigurationFileForTest(t, `{
  "profile": "kpn",
  "wan": {
    "interface": "eth8",
    "vlan": 4,
    "vlanInterface": "iptv",
    "vlanMAC": "02:00:00:00:00:01",
    "dhcp": true,
    "dhcpOptions": ["-O", "staticroutes", "-V", "IPTV_RG"],
    "allowDefaultRoute": true,
    "natDestinations": ["213.75.0.0/16"],
    "staticRoutes": ["198.51.100.0/24"]
  },
  "lan": {"interfaces": ["br0"]},
  "proxy": {"program": "igmpproxy", "igmpVersion": 2, "quickLeave": true, "debug": false, "sourceRanges": ["213.75.0.0/16"]},
  "telemetry": {"presets": true, "networkIdentity": true, "enabled": true, "errors": true, "logs": true, "metrics": true, "tracing": true, "traceRate": 1}
}
`)
	value, err := Load(path)
	if err != nil {
		t.Fatalf("the preview.1 configuration file failed to load: %v", err)
	}
	if value.WAN.DHCPRoutes != RoutesAllowDefault {
		t.Fatalf("allowDefaultRoute true loaded as dhcpRoutes %q, want %q", value.WAN.DHCPRoutes, RoutesAllowDefault)
	}
	if value.Telemetry.RemoteReportingConsented() {
		t.Fatalf("telemetry without a consent answer loaded with remote reporting on: %+v", value.Telemetry)
	}
}

func TestDecodeAcceptsTheJSONOfAFullySetConfiguration(t *testing.T) {
	t.Parallel()
	everyFieldSet := Config{
		Profile: "custom",
		WAN: WAN{
			Interface: "eth8", VLAN: 4, VLANInterface: "iptv", VLANMAC: "02:00:00:00:00:01",
			DHCP: true, DHCPOptions: []string{"-O", "staticroutes"}, DHCPRoutes: RoutesNATDestinations,
			StaticAddress: "10.0.0.2/24", NATDestinations: []string{"213.75.0.0/16"}, StaticRoutes: []string{"198.51.100.0/24"},
		},
		LAN:   LAN{Interfaces: []string{"br0"}},
		Proxy: Proxy{Program: ProxyImproxy, IGMPVersion: 3, MLDVersion: 2, QuickLeave: true, Debug: true, SourceRanges: []string{"213.75.0.0/16"}},
		Telemetry: Telemetry{
			Consent: TelemetryConsentGranted, Presets: true, NetworkIdentity: true, Enabled: true,
			Errors: true, Logs: true, Metrics: true, Tracing: true, TraceRate: 0.5,
		},
	}
	data, err := json.Marshal(everyFieldSet)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeConfig(data)
	if err != nil {
		t.Fatalf("decodeConfig rejected the JSON of a fully set configuration: %v", err)
	}
	if !reflect.DeepEqual(decoded, everyFieldSet) {
		t.Fatalf("decoded %+v, want %+v", decoded, everyFieldSet)
	}
}

func TestLoadRejectsAnEmptyFileAndDataAfterTheConfigurationObject(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		contents string
		want     error
	}{
		"empty file":             {contents: " \n", want: errConfigurationFileIsEmpty},
		"second object":          {contents: configurationFileWithEverySectionPresent + "\n{}\n", want: errConfigurationFileHasDataAfterTheConfigurationObject},
		"text after the object":  {contents: configurationFileWithEverySectionPresent + " x", want: errConfigurationFileHasDataAfterTheConfigurationObject},
		"only trailing newlines": {contents: configurationFileWithEverySectionPresent + "\n\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := writeConfigurationFileForTest(t, test.contents)
			_, err := Load(path)
			if !errors.Is(err, test.want) {
				t.Fatalf("load returned %v, want %v", err, test.want)
			}
			if err != nil && !strings.Contains(err.Error(), path) {
				t.Fatalf("the load error %q leaves out the file %s", err, path)
			}
		})
	}
}

// A provider outside the Netherlands may carry IPTV over IPv6, so MLD is
// configurable; only improxy can do it.
func TestMLDVersionRange(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		version int
		program string
		want    error
	}{
		"off":              {version: 0, program: ProxyImproxy},
		"MLDv1":            {version: 1, program: ProxyImproxy},
		"MLDv2":            {version: MaxMLDVersion, program: ProxyImproxy},
		"too high":         {version: MaxMLDVersion + 1, program: ProxyImproxy, want: errMLDVersion},
		"negative":         {version: -1, program: ProxyImproxy, want: errMLDVersion},
		"igmpproxy has no": {version: MaxMLDVersion, program: ProxyIgmpproxy, want: errMLDNeedsIMProxy},
		"igmpproxy off":    {version: 0, program: ProxyIgmpproxy},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			value := withPorts(DefaultKPN())
			value.Proxy.Program = test.program
			value.Proxy.MLDVersion = test.version
			if test.program == ProxyIgmpproxy {
				value.Proxy.SourceRanges = []string{"213.75.0.0/16"}
			}
			err := value.Validate()
			if !errors.Is(err, test.want) {
				t.Fatalf("validate returned %v, want %v", err, test.want)
			}
		})
	}
}

func TestLegacyRangesGatewayDestinationSelectsNATDestinationRoutes(t *testing.T) {
	t.Parallel()
	for flag, want := range map[string]RoutePolicy{
		"IPTV_WAN_RANGES_GW_DEST=true\n":  RoutesNATDestinations,
		"IPTV_WAN_RANGES_GW_DEST=false\n": RoutesAllowDefault,
		"":                                RoutesAllowDefault,
		"IPTV_WAN_RANGES_GW_DEST=true\nNO_GATEWAY=\"iptv\"\n": RoutesNone,
	} {
		value := importLegacyString(t, "IPTV_WAN_VLAN=6\nIPTV_WAN_RANGES=\"10.0.0.0/8 85.206.131.0/24\"\n"+flag)
		if value.WAN.DHCPRoutes != want {
			t.Errorf("dhcpRoutes = %q for %q, want %q", value.WAN.DHCPRoutes, flag, want)
		}
	}
}

func TestInterfaceNamesFollowTheKernelRules(t *testing.T) {
	t.Parallel()
	for name, valid := range map[string]bool{
		"eth8": true, "eth8.35": true, "br-lan_1": true, "iptv": true,
		"eth8:1": false, "../bad": false, "eth 8": false, "..": false, "averylonginterface": false,
	} {
		if got := ValidateInterfaceName(name) == nil; got != valid {
			t.Errorf("ValidateInterfaceName(%q) valid = %v, want %v", name, got, valid)
		}
	}
}
