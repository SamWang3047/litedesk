package main

// 浏览器 KeyboardEvent.code（物理键位，与键盘布局无关）→ Windows Set-1 扫描码。
// 用扫描码注入，被控端的输入法/键盘布局照常工作（中文输入由被控端的输入法完成）。
// 少数没有稳定扫描码的键（Pause、多媒体键）用虚拟键码 vk。

type keyDef struct {
	scan uint16
	ext  bool   // E0 扩展键
	vk   uint16 // 非 0 时按虚拟键码注入
}

var keymap = map[string]keyDef{
	"Escape": {scan: 0x01}, "Digit1": {scan: 0x02}, "Digit2": {scan: 0x03}, "Digit3": {scan: 0x04},
	"Digit4": {scan: 0x05}, "Digit5": {scan: 0x06}, "Digit6": {scan: 0x07}, "Digit7": {scan: 0x08},
	"Digit8": {scan: 0x09}, "Digit9": {scan: 0x0A}, "Digit0": {scan: 0x0B}, "Minus": {scan: 0x0C},
	"Equal": {scan: 0x0D}, "Backspace": {scan: 0x0E}, "Tab": {scan: 0x0F},
	"KeyQ": {scan: 0x10}, "KeyW": {scan: 0x11}, "KeyE": {scan: 0x12}, "KeyR": {scan: 0x13},
	"KeyT": {scan: 0x14}, "KeyY": {scan: 0x15}, "KeyU": {scan: 0x16}, "KeyI": {scan: 0x17},
	"KeyO": {scan: 0x18}, "KeyP": {scan: 0x19}, "BracketLeft": {scan: 0x1A}, "BracketRight": {scan: 0x1B},
	"Enter": {scan: 0x1C}, "ControlLeft": {scan: 0x1D},
	"KeyA": {scan: 0x1E}, "KeyS": {scan: 0x1F}, "KeyD": {scan: 0x20}, "KeyF": {scan: 0x21},
	"KeyG": {scan: 0x22}, "KeyH": {scan: 0x23}, "KeyJ": {scan: 0x24}, "KeyK": {scan: 0x25},
	"KeyL": {scan: 0x26}, "Semicolon": {scan: 0x27}, "Quote": {scan: 0x28}, "Backquote": {scan: 0x29},
	"ShiftLeft": {scan: 0x2A}, "Backslash": {scan: 0x2B},
	"KeyZ": {scan: 0x2C}, "KeyX": {scan: 0x2D}, "KeyC": {scan: 0x2E}, "KeyV": {scan: 0x2F},
	"KeyB": {scan: 0x30}, "KeyN": {scan: 0x31}, "KeyM": {scan: 0x32}, "Comma": {scan: 0x33},
	"Period": {scan: 0x34}, "Slash": {scan: 0x35}, "ShiftRight": {scan: 0x36},
	"NumpadMultiply": {scan: 0x37}, "AltLeft": {scan: 0x38}, "Space": {scan: 0x39}, "CapsLock": {scan: 0x3A},
	"F1": {scan: 0x3B}, "F2": {scan: 0x3C}, "F3": {scan: 0x3D}, "F4": {scan: 0x3E}, "F5": {scan: 0x3F},
	"F6": {scan: 0x40}, "F7": {scan: 0x41}, "F8": {scan: 0x42}, "F9": {scan: 0x43}, "F10": {scan: 0x44},
	"NumLock": {scan: 0x45, ext: true}, "ScrollLock": {scan: 0x46},
	"Numpad7": {scan: 0x47}, "Numpad8": {scan: 0x48}, "Numpad9": {scan: 0x49}, "NumpadSubtract": {scan: 0x4A},
	"Numpad4": {scan: 0x4B}, "Numpad5": {scan: 0x4C}, "Numpad6": {scan: 0x4D}, "NumpadAdd": {scan: 0x4E},
	"Numpad1": {scan: 0x4F}, "Numpad2": {scan: 0x50}, "Numpad3": {scan: 0x51}, "Numpad0": {scan: 0x52},
	"NumpadDecimal": {scan: 0x53}, "IntlBackslash": {scan: 0x56}, "F11": {scan: 0x57}, "F12": {scan: 0x58},
	"NumpadEqual": {scan: 0x59},
	"F13":         {scan: 0x64}, "F14": {scan: 0x65}, "F15": {scan: 0x66}, "F16": {scan: 0x67}, "F17": {scan: 0x68},
	"F18": {scan: 0x69}, "F19": {scan: 0x6A}, "F20": {scan: 0x6B}, "F21": {scan: 0x6C}, "F22": {scan: 0x6D},
	"F23": {scan: 0x6E}, "F24": {scan: 0x76},
	"KanaMode": {scan: 0x70}, "Lang2": {scan: 0x71}, "Lang1": {scan: 0x72}, "IntlRo": {scan: 0x73},
	"Convert": {scan: 0x79}, "NonConvert": {scan: 0x7B}, "IntlYen": {scan: 0x7D}, "NumpadComma": {scan: 0x7E},

	// E0 扩展键
	"NumpadEnter": {scan: 0x1C, ext: true}, "ControlRight": {scan: 0x1D, ext: true},
	"NumpadDivide": {scan: 0x35, ext: true}, "PrintScreen": {scan: 0x37, ext: true},
	"AltRight": {scan: 0x38, ext: true}, "Home": {scan: 0x47, ext: true}, "ArrowUp": {scan: 0x48, ext: true},
	"PageUp": {scan: 0x49, ext: true}, "ArrowLeft": {scan: 0x4B, ext: true}, "ArrowRight": {scan: 0x4D, ext: true},
	"End": {scan: 0x4F, ext: true}, "ArrowDown": {scan: 0x50, ext: true}, "PageDown": {scan: 0x51, ext: true},
	"Insert": {scan: 0x52, ext: true}, "Delete": {scan: 0x53, ext: true},
	"MetaLeft": {scan: 0x5B, ext: true}, "MetaRight": {scan: 0x5C, ext: true}, "ContextMenu": {scan: 0x5D, ext: true},

	// 用虚拟键码注入
	"Pause":              {vk: 0x13},
	"AudioVolumeMute":    {vk: 0xAD, ext: true},
	"AudioVolumeDown":    {vk: 0xAE, ext: true},
	"AudioVolumeUp":      {vk: 0xAF, ext: true},
	"MediaTrackNext":     {vk: 0xB0, ext: true},
	"MediaTrackPrevious": {vk: 0xB1, ext: true},
	"MediaStop":          {vk: 0xB2, ext: true},
	"MediaPlayPause":     {vk: 0xB3, ext: true},
	"BrowserBack":        {vk: 0xA6, ext: true},
	"BrowserForward":     {vk: 0xA7, ext: true},
}
