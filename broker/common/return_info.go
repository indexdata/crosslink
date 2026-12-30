package common

import (
	"fmt"

	dirapi "github.com/indexdata/crosslink/directory/api"
)

var includeReturnInfo, _ = GetDeprecatedEnvBool("RETURN_INFO", true, "use illConfig.includeReturnInfo in the supplier directory entry instead")

// IncludeReturnInfo reports whether Loaned messages from this supplier carry returnInfo.
func IncludeReturnInfo(supplier dirapi.Entry) bool {
	return IllConfigBool(supplier, includeReturnInfo, func(c dirapi.IllConfig) *bool { return c.IncludeReturnInfo })
}

// PeerNameWithSymbol formats "name (symbol)", omitting empty fields.
func PeerNameWithSymbol(name, symbol string) string {
	if symbol == "" {
		return name
	}
	if name == "" {
		return symbol
	}
	return fmt.Sprintf("%v (%v)", name, symbol)
}
