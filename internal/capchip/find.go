package capchip

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// v2DescLen is the HID report descriptor length of the second chip
// generation in normal mode. The third generation (the S models) has 54 and
// must never be sent these commands: its factory firmware treats them as a
// flash write.
const v2DescLen = 23

// known lists the USB IDs this package will talk to.
var known = map[string]string{
	"345f:2130": "MS2130",
	"345f:2131": "MS2131",
}

// Device is the HID side of a capture card.
type Device struct {
	Path    string // device node, for example /dev/hidraw2
	USBID   string // vendor:product, lower case hex
	Model   string // chip name from the known list
	DescLen int    // HID report descriptor length in bytes
}

func (d Device) String() string {
	return fmt.Sprintf("%s (%s) on %s, HID descriptor %d bytes", d.Model, d.USBID, d.Path, d.DescLen)
}

// Find locates the HID interface that belongs to the same USB device as the
// video device videoDev, through sysfs under sysRoot. Nothing is opened and
// nothing is sent to the card. No device number is configured anywhere: the
// HID node is whichever one sits beside the video device.
//
// Find refuses a card whose USB ID is not in the known list or whose HID
// report descriptor does not have the second generation length.
func Find(sysRoot, videoDev string) (Device, error) {
	var d Device
	real, err := filepath.EvalSymlinks(videoDev)
	if err != nil {
		return d, fmt.Errorf("capture device %s not found", videoDev)
	}
	iface, err := filepath.EvalSymlinks(filepath.Join(sysRoot, "class", "video4linux", filepath.Base(real), "device"))
	if err != nil {
		return d, fmt.Errorf("capture device %s is not a video4linux device", videoDev)
	}
	usb := filepath.Dir(iface)
	vid, verr := os.ReadFile(filepath.Join(usb, "idVendor"))
	pid, perr := os.ReadFile(filepath.Join(usb, "idProduct"))
	if verr != nil || perr != nil {
		return d, fmt.Errorf("capture device %s is not on USB", videoDev)
	}
	d.USBID = strings.ToLower(strings.TrimSpace(string(vid)) + ":" + strings.TrimSpace(string(pid)))
	model, ok := known[d.USBID]
	if !ok {
		return d, fmt.Errorf("%w: capture card %s is not a model this tool knows", ErrRefused, d.USBID)
	}
	d.Model = model
	// Only the device's own interface directories ("1-3:1.4") are searched.
	// Other entries, such as firmware_node/physical_nodeN, are links that
	// lead to the same HID interface a second time.
	nodes, _ := filepath.Glob(filepath.Join(usb, filepath.Base(usb)+":*", "*", "hidraw", "hidraw*"))
	if len(nodes) != 1 {
		return d, fmt.Errorf("capture card %s has %d HID interfaces, expected 1", d.USBID, len(nodes))
	}
	desc, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(nodes[0])), "report_descriptor"))
	if err != nil {
		return d, fmt.Errorf("read HID report descriptor of %s: %w", d.USBID, err)
	}
	d.DescLen = len(desc)
	d.Path = "/dev/" + filepath.Base(nodes[0])
	if d.DescLen != v2DescLen {
		return d, fmt.Errorf("%w: HID report descriptor of %s is %d bytes, not %d, so this is not the chip generation this tool is safe for", ErrRefused, d.USBID, d.DescLen, v2DescLen)
	}
	return d, nil
}
