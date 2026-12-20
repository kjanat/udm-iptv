package mroute

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
)

var (
	// ErrInterfaceNotRegistered marks a readable table without a wanted interface.
	ErrInterfaceNotRegistered = errors.New("multicast interface not registered")
	// ErrTableUnreadable marks a table that failed to read or decode.
	ErrTableUnreadable = errors.New("multicast interface table unreadable")
)

// Interfaces holds the kernel table, with its address columns as dotted
// quads, and the interface names decoded from it.
// Registration is independent of whether any receiver is currently watching.
type Interfaces struct {
	Names                          []string `json:"names"`
	KernelTableWithDottedAddresses string   `json:"kernelTableWithDottedAddresses"`
	Error                          string   `json:"error,omitempty"`
}

// UnmarshalJSON accepts a hex address table under "raw" and rewrites it with dotted addresses.
func (table *Interfaces) UnmarshalJSON(data []byte) error {
	var encoded struct {
		Names                          []string `json:"names"`
		KernelTableWithDottedAddresses string   `json:"kernelTableWithDottedAddresses"`
		KernelTableWithHexAddresses    string   `json:"raw"`
		Error                          string   `json:"error"`
	}
	if err := json.Unmarshal(data, &encoded); err != nil {
		return fmt.Errorf("decode multicast interface table: %w", err)
	}
	*table = Interfaces{Names: encoded.Names, KernelTableWithDottedAddresses: encoded.KernelTableWithDottedAddresses, Error: encoded.Error}
	if table.KernelTableWithDottedAddresses != "" || encoded.KernelTableWithHexAddresses == "" {
		return nil
	}
	decoded, err := vifTableWithDottedAddresses(encoded.KernelTableWithHexAddresses)
	table.KernelTableWithDottedAddresses = decoded
	if err != nil {
		table.Error = strings.TrimPrefix(table.Error+"\n"+err.Error(), "\n")
	}

	return nil
}

const undecodableVIFAddressPlaceholder = "undecodable"

var vifAddressColumnHeadings = []string{"Local", "Remote"}

func vifTableWithDottedAddresses(table string) (string, error) {
	header, rows, headerEndsWithANewline := strings.Cut(table, "\n")
	addressColumnHeadingByRowField := vifAddressColumnHeadingByRowField(strings.Fields(header))
	if len(addressColumnHeadingByRowField) == 0 {
		return table, nil
	}
	var decoded strings.Builder
	decoded.WriteString(header)
	if !headerEndsWithANewline {
		return decoded.String(), nil
	}
	decoded.WriteByte('\n')
	var decodeErrors error
	for rowNumber, row := range strings.SplitAfter(rows, "\n") {
		decodedRow, err := vifRowWithDottedAddresses(row, rowNumber+1, addressColumnHeadingByRowField)
		decoded.WriteString(decodedRow)
		decodeErrors = errors.Join(decodeErrors, err)
	}

	return decoded.String(), decodeErrors
}

func vifAddressColumnHeadingByRowField(headings []string) map[int]string {
	addressColumnHeadingByRowField := map[int]string{}
	for headingIndex, heading := range headings {
		if slices.Contains(vifAddressColumnHeadings, heading) {
			// The kernel's Interface heading spans the index and name columns of each row.
			addressColumnHeadingByRowField[headingIndex+vifColumns-1] = heading
		}
	}

	return addressColumnHeadingByRowField
}

func vifRowWithDottedAddresses(row string, rowNumber int, addressColumnHeadingByRowField map[int]string) (string, error) {
	var decoded strings.Builder
	var decodeErrors error
	for fieldIndex, position := 0, 0; position < len(row); fieldIndex++ {
		fieldStart := position + strings.IndexFunc(row[position:], isNotTableSpace)
		if fieldStart < position {
			decoded.WriteString(row[position:])

			break
		}
		fieldEnd := len(row)
		if length := strings.IndexFunc(row[fieldStart:], isTableSpace); length >= 0 {
			fieldEnd = fieldStart + length
		}
		decoded.WriteString(row[position:fieldStart])
		field := row[fieldStart:fieldEnd]
		if heading, isAddressColumn := addressColumnHeadingByRowField[fieldIndex]; isAddressColumn {
			dotted, decodable := dottedVIFAddress(field)
			if !decodable {
				dotted = undecodableVIFAddressPlaceholder
				decodeErrors = errors.Join(decodeErrors, fmt.Errorf("%w: %s column of row %d", errAddress, heading, rowNumber))
			}
			field = dotted
		}
		decoded.WriteString(field)
		position = fieldEnd
	}

	return decoded.String(), decodeErrors
}

func isTableSpace(character rune) bool {
	return character == ' ' || character == '\t' || character == '\n' || character == '\r'
}

func isNotTableSpace(character rune) bool {
	return !isTableSpace(character)
}

const kernelHexAddressDigits = 8

func dottedVIFAddress(field string) (string, bool) {
	if len(field) != kernelHexAddressDigits {
		return "", false
	}
	address, decodable := procAddress(field)
	if !decodable {
		return "", false
	}

	return address.String(), true
}

func readTableData(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, readLimit+1))
	if err != nil {
		return data, fmt.Errorf("read multicast table: %w", err)
	}
	if len(data) > readLimit {
		return data[:readLimit], errTruncated
	}
	return data, nil
}

// ReadInterfaces reads the IPv4 VIF or IPv6 MIF table in this network namespace.
func ReadInterfaces(ipv6 bool) Interfaces {
	name := "net/ip_mr_vif"
	if ipv6 {
		name = "net/ip6_mr_vif"
	}
	return ReadInterfacesFromFileSystem(os.DirFS("/proc"), name)
}

// ReadInterfacesFromFileSystem reads the VIF or MIF table at name in system.
func ReadInterfacesFromFileSystem(system fs.FS, name string) Interfaces {
	file, err := system.Open(name)
	if err != nil {
		return Interfaces{Error: fmt.Sprintf("read %s: %v", name, err)}
	}
	defer func() { _ = file.Close() }()
	// Preserve evidence even if decoding fails; never accept a truncated table.
	data, err := readTableData(file)
	table, decodeErr := vifTableWithDottedAddresses(string(data))
	result := Interfaces{KernelTableWithDottedAddresses: table}
	err = errors.Join(err, decodeErr)
	if err == nil {
		var names map[string]string
		names, err = parseVIFs(bytes.NewReader(data))
		for _, name := range names {
			result.Names = append(result.Names, name)
		}
		slices.Sort(result.Names)
	}
	if err != nil {
		result.Error = fmt.Sprintf("read %s: %v", name, err)
	}
	return result
}

// Check requires every requested interface, not active forwarding entries.
func (table Interfaces) Check(wanted []string) error {
	if table.Error != "" {
		return fmt.Errorf("%w: %s", ErrTableUnreadable, table.Error)
	}
	var missing []string
	for _, name := range wanted {
		if !slices.Contains(table.Names, name) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s", ErrInterfaceNotRegistered, strings.Join(missing, ", "))
	}
	return nil
}
