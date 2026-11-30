package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var mmcDataDiskPath = regexp.MustCompile(`^/dev/mmcblk[0-9]+$`)

// Zero indicates that a field was not defined. Keep the A/B codes separate:
// each represents an interval for a different type of flash memory.
type emmcHealth struct {
	LifeTimeA byte `json:"lifeTimeA,omitempty"`
	LifeTimeB byte `json:"lifeTimeB,omitempty"`
	PreEOL    byte `json:"preEol,omitempty"`
}

// Linux exposes the card type and the cached EXT_CSD wear fields via sysfs.
// SD cards use the same mmcblkN naming convention but do not have EXT_CSD.
func readMMCDiskHealth(disk *Disk, blockClassDir string) bool {
	if !mmcDataDiskPath.MatchString(disk.Path) {
		return false
	}
	deviceDir := filepath.Join(blockClassDir, filepath.Base(disk.Path), "device")
	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(deviceDir, name))
		return strings.TrimSpace(string(data))
	}
	disk.SmartStatus = "unavailable"
	switch read("type") {
	case "MMC":
		disk.Transport = "emmc"
		// lsblk may leave the model and firmware empty for native MMC cards.
		// Preserve the card's own strings rather than guessing a vendor model.
		if name := read("name"); name != "" && (disk.Model == "" || disk.Model == "未知型号") {
			disk.Model = name
		}
		if firmware := read("fwrev"); firmware != "" && (disk.Firmware == nil || *disk.Firmware == "") {
			disk.Firmware = strPtr(firmware)
		}
		health := &emmcHealth{PreEOL: decodeMMCHealthCode(read("pre_eol_info"), 3)}
		if fields := strings.Fields(read("life_time")); len(fields) == 2 {
			health.LifeTimeA = decodeMMCHealthCode(fields[0], 0x0b)
			health.LifeTimeB = decodeMMCHealthCode(fields[1], 0x0b)
		}
		disk.EmmcHealth = health
	case "SD":
		disk.Transport = "sd"
	default:
		disk.Transport = "mmc"
	}
	return true
}

func decodeMMCHealthCode(text string, max byte) byte {
	value, err := strconv.ParseUint(text, 0, 8)
	if err != nil || value > uint64(max) {
		return 0
	}
	return byte(value)
}

func wearPercent(value interface{}, max float64) *float64 {
	percent := finiteNumber(value)
	if percent != nil && *percent >= 0 && *percent <= max && *percent == float64(int(*percent)) {
		return percent
	}
	return nil
}

// Prefer the standardized ATA SSD statistics page. When it is unavailable,
// use smartctl's drive-specific names rather than inferring units from an ID.
func ataPercentageUsed(data *smartctlOutput) *float64 {
	if stats := data.AtaDeviceStatistics; stats != nil {
		for _, page := range stats.Pages {
			if page.Number != 0x07 {
				continue
			}
			for _, entry := range page.Table {
				if entry.Offset == 0x008 && entry.Flags.Valid {
					if percent := wearPercent(entry.Value, 255); percent != nil {
						return percent
					}
				}
			}
		}
	}
	if data.AtaSmartAttributes == nil {
		return nil
	}
	var used, remaining *float64
	for _, attr := range data.AtaSmartAttributes.Table {
		switch strings.ToLower(attr.Name) {
		case "percent_lifetime_used", "perc_rated_life_used":
			if percent := wearPercent(rawValueOf(&attr), 255); percent != nil {
				used = percent
			}
		case "ssd_life_left", "ssd_life_left_perc", "percent_lifetime_remain", "perc_rated_life_remain", "remaining_lifetime_perc":
			if percent := wearPercent(attr.Value, 100); percent != nil {
				remaining = percent
			}
		}
	}
	if used != nil {
		return used
	}
	if remaining != nil {
		percent := 100 - *remaining
		return &percent
	}
	return nil
}
