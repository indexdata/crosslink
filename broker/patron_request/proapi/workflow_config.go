package proapi

import (
	"encoding/json"
	"fmt"
)

// UnmarshalJSON enforces the closed workflow setting registry when loading models.
func (c *WorkflowIllConfigCondition) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	var condition WorkflowIllConfigCondition
	for name, raw := range fields {
		var value *bool
		if err := json.Unmarshal(raw, &value); err != nil || value == nil {
			return fmt.Errorf("workflow setting %q must be a boolean", name)
		}
		switch name {
		case "autoAcceptRetry":
			condition.AutoAcceptRetry = value
		case "autoAcceptCancellation":
			condition.AutoAcceptCancellation = value
		default:
			return fmt.Errorf("unknown workflow setting %q", name)
		}
	}
	*c = condition
	return nil
}
