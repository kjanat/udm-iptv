package mroute

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func TestPartialStartupFixtures(t *testing.T) {
	for _, name := range []string{"partial-startup.vif", "recovered-startup.vif"} {
		t.Run(name, func(t *testing.T) {
			table := ReadInterfacesFromFileSystem(os.DirFS("testdata"), name)
			if table.Error != "" {
				t.Fatal(table.Error)
			}
			err := table.Check([]string{"wan", "br0", "br2"})
			if name == "partial-startup.vif" {
				if err == nil || !strings.Contains(err.Error(), "br2") {
					t.Fatalf("partial registration passed: %v", err)
				}
			} else if err != nil {
				t.Fatalf("idle, recovered registration failed: %v", err)
			}
		})
	}
}

func TestInterfaceRegistrationEvidence(t *testing.T) {
	for _, test := range []struct{ name, kernelTable, tableWithDottedAddresses, want string }{
		{"partial", routerVIFs, routerVIFsWithDottedAddresses, "br2"},
		{"empty-table", "Interface\n", "Interface\n", "iptv, br0, br2"},
		{"truncated", "Interface\n1", "Interface\n1", "truncated"},
		{"invalid-header", "oops\n1 br0\n", "oops\n1 br0\n", "header"},
		{"invalid-index", "Interface\noops br0\n", "Interface\noops br0\n", "index"},
		{"complete-idle", "Interface\n0 iptv 0 0\n1 br0 0 0\n2 br2 0 0\n", "Interface\n0 iptv 0 0\n1 br0 0 0\n2 br2 0 0\n", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			files := fstest.MapFS{"vif": {Data: []byte(test.kernelTable)}}
			table := ReadInterfacesFromFileSystem(files, "vif")
			if table.KernelTableWithDottedAddresses != test.tableWithDottedAddresses {
				t.Fatalf("kernel table = %q, want %q", table.KernelTableWithDottedAddresses, test.tableWithDottedAddresses)
			}
			err := table.Check([]string{"iptv", "br0", "br2"})
			if test.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Check = %v, want %q", err, test.want)
			}
		})
	}
}

func TestInterfaceCheckSeparatesUnreadableTablesFromMissingInterfaces(t *testing.T) {
	if err := ReadInterfacesFromFileSystem(fstest.MapFS{}, "missing").Check([]string{"br0"}); !errors.Is(err, ErrTableUnreadable) || errors.Is(err, ErrInterfaceNotRegistered) {
		t.Fatalf("unreadable table: %v", err)
	}
	if err := ReadInterfacesFromFileSystem(fstest.MapFS{"vif": {Data: []byte("Interface\n")}}, "vif").Check([]string{"br0"}); !errors.Is(err, ErrInterfaceNotRegistered) || errors.Is(err, ErrTableUnreadable) {
		t.Fatalf("readable table without br0: %v", err)
	}
}

func TestInterfaceEvidenceRejectsOversize(t *testing.T) {
	table := ReadInterfacesFromFileSystem(fstest.MapFS{"vif": {Data: []byte("Interface\n" + strings.Repeat(" ", readLimit))}}, "vif")
	if table.Error == "" || len(table.KernelTableWithDottedAddresses) != readLimit {
		t.Fatalf("oversize table: error=%q bytes=%d", table.Error, len(table.KernelTableWithDottedAddresses))
	}
}

const routerVIFsWithDottedAddresses = `Interface      BytesIn  PktsIn  BytesOut PktsOut Flags Local    Remote
 1 br0               0       0  9800301671 7353563 00000 192.168.10.1 0.0.0.0
 2 iptv       9800228739 7353500         0       0 00000 10.207.71.227 0.0.0.0
`

func TestInterfaceTableShowsVIFAddressesAsDottedQuads(t *testing.T) {
	const vifHeader = "Interface      BytesIn  PktsIn  BytesOut PktsOut Flags Local    Remote"
	const mifHeader = "Interface      BytesIn  PktsIn  BytesOut PktsOut Flags"
	for _, test := range []struct {
		name, kernelTable, tableWithDottedAddresses, wantError string
		wantNames                                              []string
	}{
		{
			name:                     "private local address and zero remote address",
			kernelTable:              vifHeader + "\n 1 br0               0       0         0       0 00000 010AA8C0 00000000\n",
			tableWithDottedAddresses: vifHeader + "\n 1 br0               0       0         0       0 00000 192.168.10.1 0.0.0.0\n",
			wantNames:                []string{"br0"},
		},
		{
			name:                     "tunnel remote address",
			kernelTable:              vifHeader + "\n 3 tun0              0       0         0       0 00001 0200A8C0 0101A8C0\n",
			tableWithDottedAddresses: vifHeader + "\n 3 tun0              0       0         0       0 00001 192.168.0.2 192.168.1.1\n",
			wantNames:                []string{"tun0"},
		},
		{
			name:                     "IPv6 MIF table without address columns",
			kernelTable:              mifHeader + "\n 0 iptv              0       0         0       0 00000\n",
			tableWithDottedAddresses: mifHeader + "\n 0 iptv              0       0         0       0 00000\n",
			wantNames:                []string{"iptv"},
		},
		{
			name:                     "row ending before the address columns",
			kernelTable:              vifHeader + "\n0 iptv 0 0\n",
			tableWithDottedAddresses: vifHeader + "\n0 iptv 0 0\n",
			wantNames:                []string{"iptv"},
		},
		{
			name:                     "header without a newline",
			kernelTable:              vifHeader,
			tableWithDottedAddresses: vifHeader,
		},
		{
			name:                     "undecodable local address",
			kernelTable:              vifHeader + "\n 1 br0 0 0 0 0 00000 010AA8C 00000000\n 2 iptv 0 0 0 0 00000 E347CF0A 0000000G\n",
			tableWithDottedAddresses: vifHeader + "\n 1 br0 0 0 0 0 00000 undecodable 0.0.0.0\n 2 iptv 0 0 0 0 00000 10.207.71.227 undecodable\n",
			wantError:                "invalid multicast table address: Local column of row 1\ninvalid multicast table address: Remote column of row 2",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			table := ReadInterfacesFromFileSystem(fstest.MapFS{"vif": {Data: []byte(test.kernelTable)}}, "vif")
			if table.KernelTableWithDottedAddresses != test.tableWithDottedAddresses {
				t.Fatalf("kernel table = %q, want %q", table.KernelTableWithDottedAddresses, test.tableWithDottedAddresses)
			}
			if test.wantError == "" {
				if table.Error != "" || !slices.Equal(table.Names, test.wantNames) {
					t.Fatalf("names = %q, error = %q, want names %q", table.Names, table.Error, test.wantNames)
				}

				return
			}
			if table.Error != "read vif: "+test.wantError || !errors.Is(table.Check(nil), ErrTableUnreadable) {
				t.Fatalf("error = %q, want %q", table.Error, test.wantError)
			}
		})
	}
}

func TestOversizeInterfaceTableShowsVIFAddressesAsDottedQuads(t *testing.T) {
	kernelTable := routerVIFs + strings.Repeat(" ", readLimit)
	table := ReadInterfacesFromFileSystem(fstest.MapFS{"vif": {Data: []byte(kernelTable)}}, "vif")
	if !strings.HasPrefix(table.KernelTableWithDottedAddresses, routerVIFsWithDottedAddresses) || strings.Contains(table.KernelTableWithDottedAddresses, "010AA8C0") {
		t.Fatal("oversize table lost the dotted addresses or kept the kernel hex addresses")
	}
	if table.Error != "read vif: "+errTruncated.Error() {
		t.Fatalf("error = %q", table.Error)
	}
}

func TestInterfacesDecodeTheHexTableUnderRawWithDottedAddresses(t *testing.T) {
	for _, test := range []struct {
		name, encoded string
		want          Interfaces
	}{
		{
			name:    "hex table under raw",
			encoded: `{"names":["br0"],"raw":"Interface Flags Local Remote\n1 br0 00000 010AA8C0 00000000\n"}`,
			want:    Interfaces{Names: []string{"br0"}, KernelTableWithDottedAddresses: "Interface Flags Local Remote\n1 br0 00000 192.168.10.1 0.0.0.0\n"},
		},
		{
			name:    "dotted table beside a hex table under raw",
			encoded: `{"names":["br0"],"kernelTableWithDottedAddresses":"Interface Flags Local Remote\n1 br0 00000 192.168.10.1 0.0.0.0\n","raw":"Interface Flags Local Remote\n1 br0 00000 0100A8C0 00000000\n"}`,
			want:    Interfaces{Names: []string{"br0"}, KernelTableWithDottedAddresses: "Interface Flags Local Remote\n1 br0 00000 192.168.10.1 0.0.0.0\n"},
		},
		{
			name:    "undecodable address under raw",
			encoded: `{"raw":"Interface Flags Local Remote\n1 br0 00000 010AA8C 00000000\n"}`,
			want:    Interfaces{KernelTableWithDottedAddresses: "Interface Flags Local Remote\n1 br0 00000 undecodable 0.0.0.0\n", Error: "invalid multicast table address: Local column of row 1"},
		},
		{
			name:    "undecodable address under raw beside a read error",
			encoded: `{"raw":"Interface Flags Local Remote\n1 br0 00000 010AA8C 00000000","error":"read net/ip_mr_vif: multicast table is truncated"}`,
			want:    Interfaces{KernelTableWithDottedAddresses: "Interface Flags Local Remote\n1 br0 00000 undecodable 0.0.0.0", Error: "read net/ip_mr_vif: multicast table is truncated\ninvalid multicast table address: Local column of row 1"},
		},
		{
			name:    "no table",
			encoded: `{"error":"read net/ip_mr_vif: permission denied"}`,
			want:    Interfaces{Error: "read net/ip_mr_vif: permission denied"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var decoded Interfaces
			if err := json.Unmarshal([]byte(test.encoded), &decoded); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded, test.want) {
				t.Fatalf("decoded = %+v, want %+v", decoded, test.want)
			}
		})
	}
	var decoded Interfaces
	if err := json.Unmarshal([]byte(`{"names":"br0"}`), &decoded); err == nil || !strings.Contains(err.Error(), "decode multicast interface table") {
		t.Fatalf("malformed interfaces error = %v", err)
	}
}

func TestInterfacesSurviveAJSONRoundTrip(t *testing.T) {
	table := ReadInterfacesFromFileSystem(fstest.MapFS{"vif": {Data: []byte(routerVIFs)}}, "vif")
	data, err := json.Marshal(table)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Interfaces
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, table) {
		t.Fatalf("decoded = %+v, want %+v", decoded, table)
	}
}
