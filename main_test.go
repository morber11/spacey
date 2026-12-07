package main

import "testing"

func TestParseHotkeyString(t *testing.T) {
	tests := []struct {
		in      string
		wantMod uint32
		wantVK  uint32
		wantErr bool
	}{
		{in: "Ctrl+Alt+S", wantMod: MOD_CONTROL | MOD_ALT, wantVK: 'S'},
		{in: "Ctrl+7", wantMod: MOD_CONTROL, wantVK: '7'},
		{in: "Ctrl+.", wantErr: true}, // '.' is 0x2E, which is VK_DELETE
		{in: "Ctrl+;", wantErr: true}, // ';' is 0x3B, an undefined virtual key
	}

	for _, tt := range tests {
		mod, vk, err := parseHotkeyString(tt.in)
		if tt.wantErr {
			if err == nil {
				t.Errorf("parseHotkeyString(%q) = (%#x, %#x, nil), want error", tt.in, mod, vk)
			}
			continue
		}
		if err != nil || mod != tt.wantMod || vk != tt.wantVK {
			t.Errorf("parseHotkeyString(%q) = (%#x, %#x, %v), want (%#x, %#x, nil)",
				tt.in, mod, vk, err, tt.wantMod, tt.wantVK)
		}
	}
}
