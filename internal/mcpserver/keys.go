package mcpserver

import (
	"errors"
	"fmt"

	"github.com/Srv-02/openlamt/internal/kvm"
)

// parseCombo splits a combo such as "Ctrl+Alt+Delete" into its keys, pressed in this order
// (kvm.ParseCombo, shared with the app's shortcut bar). The error quotes the names short.
func parseCombo(s string) ([]kvm.Key, error) {
	keys, err := kvm.ParseCombo(s)
	var ce *kvm.ComboError
	if !errors.As(err, &ce) {
		return keys, err
	}
	switch ce.Problem {
	case kvm.ComboTooLong:
		return nil, fmt.Errorf("%s has more than %d keys", quoteShort(s), kvm.MaxComboKeys)
	case kvm.ComboEmptyKey:
		return nil, fmt.Errorf("%s has an empty key name", quoteShort(s))
	case kvm.ComboUnknownKey:
		return nil, fmt.Errorf("unknown key %s in %s", quoteShort(ce.Part), quoteShort(s))
	}
	return nil, fmt.Errorf("%s names the key %s twice", quoteShort(s), ce.Key)
}
