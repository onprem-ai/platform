package hardware

import (
	"encoding/json"
	"strings"
)

// MarshalInventoryJSON serializes the inventory to the JSON blob the
// persistence layer stores: snake_case field names, null for missing
// values, and no HTML escaping — a device name may contain an ampersand,
// and the stored blob format carries it raw, so the encoder must not
// escape it.
func MarshalInventoryJSON(inventory Inventory) ([]byte, error) {
	var builder strings.Builder
	encoder := json.NewEncoder(&builder)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(inventory); err != nil {
		return nil, err
	}
	return []byte(strings.TrimSuffix(builder.String(), "\n")), nil
}
