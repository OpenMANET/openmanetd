package device

import (
	evdev "github.com/gvalkov/golang-evdev"
)

// FindEvdev searches for a Linux input device whose name matches deviceName
// within the glob pattern devicePath. Returns nil if not found or on error.
// The caller closes the device.
func FindEvdev(devicePath, deviceName string) *evdev.InputDevice {
	devs, err := evdev.ListInputDevices(devicePath)
	if err != nil {
		return nil
	}

	return keepNamed(devs, deviceName)
}

// keepNamed returns the first of devs that has this name, and closes all others. While a
// button is missing, the search runs again and again.
func keepNamed(devs []*evdev.InputDevice, name string) *evdev.InputDevice {
	var found *evdev.InputDevice

	for _, d := range devs {
		if found == nil && d.Name == name {
			found = d

			continue
		}

		_ = d.File.Close()
	}

	return found
}
