//go:build !linux

package player

import "errors"

// ListAudioDevices returns available audio output devices on non-Linux platforms.
func ListAudioDevices() []AudioDevice {
	return nil
}

// ConnectBluetooth connects a paired Bluetooth audio device by MAC address.
func ConnectBluetooth(mac string) error {
	return errors.New("bluetooth connection is only supported on Linux")
}

// ScanBluetooth scans for nearby Bluetooth devices.
func ScanBluetooth(seconds int) ([]ScannedBluetoothDevice, error) {
	return nil, errors.New("bluetooth scanning is only supported on Linux")
}

// PairAndConnectBluetooth pairs, trusts, and connects a Bluetooth device by MAC address.
func PairAndConnectBluetooth(mac string) error {
	return errors.New("bluetooth pairing is only supported on Linux")
}

// EnsureBluetoothConnected checks if a Bluetooth device is connected and attempts to reconnect if not.
func EnsureBluetoothConnected(mac string) (bool, error) {
	return false, nil
}
