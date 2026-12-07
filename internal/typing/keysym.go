package typing

// X11 keysyms. Printable keys use their ASCII value (unshifted, US position).
const (
	// KeyReturn is the Enter key.
	KeyReturn uint32 = 0xff0d
	// KeyTab is the Tab key.
	KeyTab uint32 = 0xff09
	// KeySpace is the space bar.
	KeySpace uint32 = 0x20
	// KeyShiftL is the left Shift key.
	KeyShiftL uint32 = 0xffe1
	// KeyAltR is the right Alt key, used as AltGr: AMT passes Alt_R on by position and the
	// target turns it into AltGr (measured on AMT 16.1; ISO_Level3_Shift, 0xfe03, does not work).
	KeyAltR uint32 = 0xffea
	// KeyISO is the extra key of ISO keyboards left of Z (German "< > |"). It has no X11 keysym;
	// AMT takes Intel's code for it (internal/kvm IntlBackslash, measured on AMT 16.1).
	KeyISO uint32 = 0x17170056
)

// isoKey is KeyISO as the position of a key definition.
const isoKey = rune(KeyISO)
