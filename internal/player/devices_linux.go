//go:build linux

package player

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	btOpMu sync.Mutex
	btBusy atomic.Bool
)

var aplayLineRe = regexp.MustCompile(`^card\s+(\d+):\s+([^\s]+)\s+\[([^\]]+)\],\s+device\s+(\d+):\s+([^\[]+)\[([^\]]+)\]`)

// ListAudioDevices discovers ALSA hardware playback devices and paired Bluetooth audio sinks.
func ListAudioDevices() []AudioDevice {
	var devices []AudioDevice

	// 1. Discover ALSA playback devices via aplay -l
	if out, err := exec.Command("aplay", "-l").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			m := aplayLineRe.FindStringSubmatch(strings.TrimSpace(line))
			if len(m) != 7 {
				continue
			}
			cardNum, cardID, cardName, devNum, devName := m[1], m[2], m[3], m[4], strings.TrimSpace(m[5])
			// Skip internal PC speaker beeper
			if strings.EqualFold(cardID, "pcsp") || strings.Contains(strings.ToLower(devName), "pcsp") {
				continue
			}
			label := fmt.Sprintf("有线/声卡: %s - %s (hw:%s,%s)", cardName, devName, cardNum, devNum)
			if strings.Contains(strings.ToLower(devName), "analog") {
				label = fmt.Sprintf("3.5mm 模拟音频 (%s)", devName)
			} else if strings.Contains(strings.ToLower(devName), "usb") {
				label = fmt.Sprintf("USB 声卡 (%s)", devName)
			}
			devices = append(devices, AudioDevice{
				ID:        fmt.Sprintf("alsa/plughw:%s,%s", cardNum, devNum),
				Name:      label,
				Kind:      "alsa",
				Connected: true,
			})
		}
	}

	// 2. Discover paired and connected Bluetooth audio devices via bluetoothctl
	btDevices := parseBluetoothDeviceSet("devices", "Paired")
	for mac, name := range parseBluetoothDeviceSet("devices", "Connected") {
		if _, exists := btDevices[mac]; !exists || btDevices[mac] == mac {
			btDevices[mac] = name
		}
	}
	for mac, name := range btDevices {
		infoOut, err := exec.Command("bluetoothctl", "info", mac).Output()
		if err != nil {
			continue
		}
		infoStr := string(infoOut)
		isAudio := strings.Contains(infoStr, "0000110b") ||
			strings.Contains(infoStr, "Audio Sink") ||
			strings.Contains(infoStr, "audio-headset") ||
			strings.Contains(infoStr, "audio-headphones") ||
			strings.Contains(infoStr, "0x0024")
		if !isAudio {
			continue
		}
		connected := strings.Contains(infoStr, "Connected: yes")
		status := "未连接"
		if connected {
			status = "已连接"
		}
		devices = append(devices, AudioDevice{
			ID:        fmt.Sprintf("alsa/bluealsa:DEV=%s,PROFILE=a2dp", mac),
			Name:      fmt.Sprintf("蓝牙: %s (%s)", name, status),
			Kind:      "bluetooth",
			Connected: connected,
			MAC:       mac,
		})
	}

	return devices
}

func disconnectOtherBluetooth(keepMAC string) {
	for mac := range parseBluetoothDeviceSet("devices", "Connected") {
		if !strings.EqualFold(mac, keepMAC) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = exec.CommandContext(ctx, "bluetoothctl", "disconnect", mac).Run()
			cancel()
		}
	}
}

func runBluetoothCmdTimeout(timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, "bluetoothctl", args...).CombinedOutput()
}

// ConnectBluetooth connects a paired Bluetooth audio device by MAC address.
func ConnectBluetooth(mac string) error {
	mac = strings.TrimSpace(mac)
	if mac == "" {
		return fmt.Errorf("empty bluetooth MAC address")
	}
	btBusy.Store(true)
	defer btBusy.Store(false)
	btOpMu.Lock()
	defer btOpMu.Unlock()

	disconnectOtherBluetooth(mac)
	out, err := runBluetoothCmdTimeout(15*time.Second, "connect", mac)
	if err != nil {
		return fmt.Errorf("bluetoothctl connect %s failed: %v (%s)", mac, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func parseBluetoothDeviceSet(args ...string) map[string]string {
	res := make(map[string]string)
	out, err := exec.Command("bluetoothctl", args...).Output()
	if err != nil {
		return res
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Device ") {
			continue
		}
		parts := strings.SplitN(strings.TrimPrefix(line, "Device "), " ", 2)
		if len(parts) < 1 {
			continue
		}
		mac := strings.TrimSpace(parts[0])
		name := mac
		if len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
			name = strings.TrimSpace(parts[1])
		}
		res[mac] = name
	}
	return res
}

var rssiLineRe = regexp.MustCompile(`RSSI:\s*(?:0x[0-9a-fA-F]+\s*\()?(-?\d+)`)

// ScanBluetooth scans for nearby named Bluetooth devices and sorts them by signal strength (RSSI).
func ScanBluetooth(seconds int) ([]ScannedBluetoothDevice, error) {
	if seconds <= 0 || seconds > 15 {
		seconds = 6
	}
	btBusy.Store(true)
	defer btBusy.Store(false)
	btOpMu.Lock()
	defer btOpMu.Unlock()

	_ = exec.Command("bluetoothctl", "power", "on").Run()
	_ = exec.Command("bluetoothctl", "pairable", "on").Run()
	_ = exec.Command("bluetoothctl", "scan", "off").Run()
	scanOut, _ := exec.Command("bluetoothctl", "--timeout", fmt.Sprintf("%d", seconds), "scan", "on").CombinedOutput()

	// Parse RSSI values seen during the live scan
	rssiMap := make(map[string]int)
	scanRssiRe := regexp.MustCompile(`Device\s+([0-9A-Fa-f:]{17})\s+RSSI:\s*(?:0x[0-9a-fA-F]+\s*\()?(-?\d+)`)
	for _, line := range strings.Split(string(scanOut), "\n") {
		if m := scanRssiRe.FindStringSubmatch(line); len(m) == 3 {
			if val, err := strconv.Atoi(m[2]); err == nil && val < 0 {
				rssiMap[strings.ToUpper(m[1])] = val
			}
		}
	}

	allDevs := parseBluetoothDeviceSet("devices")
	pairedDevs := parseBluetoothDeviceSet("devices", "Paired")
	connectedDevs := parseBluetoothDeviceSet("devices", "Connected")

	var list []ScannedBluetoothDevice
	for mac, name := range allDevs {
		// Skip unnamed devices whose name is just their MAC with dashes
		if name == mac || strings.EqualFold(strings.ReplaceAll(name, "-", ":"), mac) {
			continue
		}
		_, paired := pairedDevs[mac]
		_, connected := connectedDevs[mac]
		rssi := rssiMap[strings.ToUpper(mac)]
		if rssi == 0 {
			if infoOut, err := exec.Command("bluetoothctl", "info", mac).Output(); err == nil {
				if m := rssiLineRe.FindStringSubmatch(string(infoOut)); len(m) == 2 {
					if val, err := strconv.Atoi(m[1]); err == nil && val < 0 {
						rssi = val
					}
				}
			}
		}
		list = append(list, ScannedBluetoothDevice{
			MAC:       mac,
			Name:      name,
			Paired:    paired,
			Connected: connected,
			RSSI:      rssi,
		})
	}

	// Sort strongest signal first (e.g. -40 > -85; unknown 0 at the bottom)
	sort.Slice(list, func(i, j int) bool {
		ri, rj := list[i].RSSI, list[j].RSSI
		if ri == 0 && rj == 0 {
			return list[i].Name < list[j].Name
		}
		if ri == 0 {
			return false
		}
		if rj == 0 {
			return true
		}
		if ri != rj {
			return ri > rj
		}
		return list[i].Name < list[j].Name
	})

	return list, nil
}

// PairAndConnectBluetooth pairs, trusts, and connects a Bluetooth device by MAC address.
func PairAndConnectBluetooth(mac string) error {
	mac = strings.TrimSpace(mac)
	if mac == "" {
		return fmt.Errorf("empty bluetooth MAC address")
	}
	btBusy.Store(true)
	defer btBusy.Store(false)
	btOpMu.Lock()
	defer btOpMu.Unlock()

	disconnectOtherBluetooth(mac)
	_ = exec.Command("bluetoothctl", "scan", "off").Run()
	time.Sleep(300 * time.Millisecond)

	out, err := runBluetoothCmdTimeout(15*time.Second, "pair", mac)
	if err != nil {
		outStr := strings.TrimSpace(string(out))
		if strings.Contains(outStr, "InProgress") {
			time.Sleep(2 * time.Second)
			out, err = runBluetoothCmdTimeout(15*time.Second, "pair", mac)
			outStr = strings.TrimSpace(string(out))
		}
		if err != nil && !strings.Contains(outStr, "AlreadyExists") {
			return fmt.Errorf("配对失败: %v (%s)", err, outStr)
		}
	}
	_ = exec.Command("bluetoothctl", "trust", mac).Run()
	time.Sleep(500 * time.Millisecond)
	if out, err := runBluetoothCmdTimeout(15*time.Second, "connect", mac); err != nil {
		return fmt.Errorf("连接失败: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// EnsureBluetoothConnected checks if a Bluetooth device is connected and attempts to reconnect if not.
func EnsureBluetoothConnected(mac string) (bool, error) {
	mac = strings.TrimSpace(mac)
	if mac == "" || btBusy.Load() {
		return false, nil
	}
	if !btOpMu.TryLock() {
		return false, nil
	}
	defer btOpMu.Unlock()
	// Check if controller is available
	if out, err := exec.Command("bluetoothctl", "show").CombinedOutput(); err != nil || strings.Contains(string(out), "No default controller") {
		return false, nil
	}
	// Check current connection status
	if infoOut, err := exec.Command("bluetoothctl", "info", mac).Output(); err == nil {
		if strings.Contains(string(infoOut), "Connected: yes") {
			return false, nil
		}
	}
	// Attempt reconnect
	if out, err := exec.Command("bluetoothctl", "connect", mac).CombinedOutput(); err != nil {
		return false, fmt.Errorf("%v (%s)", err, strings.TrimSpace(string(out)))
	}
	return true, nil
}
