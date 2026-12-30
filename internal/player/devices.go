package player

// AudioDevice represents an available audio output device for mpv.
type AudioDevice struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"` // "alsa" | "bluetooth"
	Connected bool   `json:"connected"`
	MAC       string `json:"mac,omitempty"`
}

// ScannedBluetoothDevice represents a nearby Bluetooth device discovered during scanning.
type ScannedBluetoothDevice struct {
	MAC       string `json:"mac"`
	Name      string `json:"name"`
	Paired    bool   `json:"paired"`
	Connected bool   `json:"connected"`
	RSSI      int    `json:"rssi,omitempty"`
}
