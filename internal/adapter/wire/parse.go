package wire

import (
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// ParseHash reads a lowercase or uppercase hex SHA-256. A value that is not one
// is errs.Invalid naming field, and is never echoed (GO-ERR-06).
func ParseHash(op, field, s string) ([32]byte, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		return [32]byte{}, errs.InvalidField(op, field, "hex_sha256")
	}
	return [32]byte(b), nil
}

// ParseLifetime reads a token lifetime, "90d" or a Go duration such as "720h",
// for the CLI's --expires-in and the HTTP field expires_in, so the two cannot
// differ (09 §9.4). Day counts above 365 are refused here, before they could
// overflow a duration; the bounds of a duration given in another unit are the
// service's to check. An error is errs.Invalid naming expires_in.
func ParseLifetime(op, v string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(v, "d"); ok {
		n, err := strconv.Atoi(days)
		if err == nil && n > 365 {
			return 0, errs.InvalidField(op, "expires_in", "max_365_days")
		}
		if err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour, nil
		}
	} else if d, err := time.ParseDuration(v); err == nil {
		return d, nil
	}
	return 0, errs.InvalidField(op, "expires_in", "days_or_duration")
}
