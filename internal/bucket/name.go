package bucket

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// ErrInvalidName means a bucket name breaks the S3 naming rules.
var ErrInvalidName = errors.New("invalid bucket name")

// Reserved by AWS; refusing them keeps names portable to and from S3.
var (
	reservedPrefixes = []string{"xn--", "sthree-", "amzn-s3-demo-"}
	reservedSuffixes = []string{"-s3alias", "--ol-s3", ".mrap", "--x-s3", "--table-s3"}
)

// ValidateName checks a bucket name against the S3 general purpose bucket
// naming rules: 3-63 characters of lower-case letters, digits, '.' and '-',
// starting and ending with a letter or digit, not shaped like an IP address.
func ValidateName(name string) error {
	invalid := func(why string) error { return fmt.Errorf("%w %q: %s", ErrInvalidName, name, why) }

	if len(name) < 3 || len(name) > 63 {
		return invalid("must be 3-63 characters long")
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '.' && r != '-' {
			return invalid("may only contain lower-case letters, digits, '.' and '-'")
		}
	}
	if !isAlnum(name[0]) || !isAlnum(name[len(name)-1]) {
		return invalid("must start and end with a letter or digit")
	}
	if strings.Contains(name, "..") || strings.Contains(name, ".-") || strings.Contains(name, "-.") {
		return invalid("must not contain '..', '.-' or '-.'")
	}
	if net.ParseIP(name) != nil {
		return invalid("must not be formatted as an IP address")
	}
	for _, p := range reservedPrefixes {
		if strings.HasPrefix(name, p) {
			return invalid("uses the reserved prefix " + p)
		}
	}
	for _, s := range reservedSuffixes {
		if strings.HasSuffix(name, s) {
			return invalid("uses the reserved suffix " + s)
		}
	}
	return nil
}

func isAlnum(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') }
