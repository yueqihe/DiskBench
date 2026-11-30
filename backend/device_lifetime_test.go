package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmmcLifetimeReadFromCardTypeAndSysfs(t *testing.T) {
	root := t.TempDir()
	device := filepath.Join(root, "mmcblk0", "device")
	if err := os.MkdirAll(device, 0755); err != nil {
		t.Fatal(err)
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(device, name), []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("type", "MMC\n")
	write("name", "C23E00\n")
	write("fwrev", "0x0400000000000000\n")
	write("life_time", "0x03 0x0b\n")
	write("pre_eol_info", "0x02\n")
	disk := Disk{Path: "/dev/mmcblk0"}
	if !readMMCDiskHealth(&disk, root) || disk.Transport != "emmc" || disk.EmmcHealth == nil || *disk.EmmcHealth != (emmcHealth{3, 11, 2}) {
		t.Fatalf("unexpected MMC health: %+v", disk)
	}
	if disk.Model != "C23E00" || disk.Firmware == nil || *disk.Firmware != "0x0400000000000000" {
		t.Fatalf("MMC identity should fall back to sysfs when lsblk omits it: %+v", disk)
	}
	report, err := readSmartReport(disk, func(string) string {
		t.Fatal("eMMC health must not require smartctl")
		return ""
	}, nil)
	if err != nil || !strings.Contains(report.Output, "DEVICE_LIFE_TIME_EST_TYP_B: 0x0b") || !strings.Contains(report.Output, "PRE_EOL_INFO: 0x02") {
		t.Fatalf("unexpected eMMC report: %+v, %v", report, err)
	}

	write("life_time", "0x00 0x0c\n")
	write("pre_eol_info", "0xff\n")
	unsupported := Disk{Path: disk.Path}
	readMMCDiskHealth(&unsupported, root)
	if unsupported.EmmcHealth == nil || *unsupported.EmmcHealth != (emmcHealth{}) {
		t.Fatalf("undefined/reserved fields must not look like real wear data: %+v", unsupported.EmmcHealth)
	}

	write("type", "SD\n")
	sd := Disk{Path: disk.Path}
	if !readMMCDiskHealth(&sd, root) || sd.Transport != "sd" || sd.EmmcHealth != nil {
		t.Fatalf("SD card mislabeled: %+v", sd)
	}
	part := Disk{Path: "/dev/mmcblk0boot0"}
	if readMMCDiskHealth(&part, root) {
		t.Fatal("a boot partition was handled as a card")
	}
}

func TestSSDEnduranceUsesDocumentedFields(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		want         int // negative means no valid value
	}{
		{"standard ATA stats take precedence", `"ata_device_statistics":{"pages":[{"number":7,"table":[{"offset":8,"value":7,"flags":{"valid":true}}]}]},"ata_smart_attributes":{"table":[{"id":231,"name":"SSD_Life_Left","value":86,"raw":{"value":10000}}]}`, 7},
		{"invalid ATA statistic falls back to normalized value", `"ata_device_statistics":{"pages":[{"number":7,"table":[{"offset":8,"value":0,"flags":{"valid":false}}]}]},"ata_smart_attributes":{"table":[{"id":231,"name":"SSD_Life_Left","value":86,"raw":{"value":10000}}]}`, 14},
		{"explicit ATA used attribute", `"ata_smart_attributes":{"table":[{"id":202,"name":"Perc_Rated_Life_Used","value":100,"raw":{"value":4}}]}`, 4},
		{"ambiguous wear counter is not a percentage", `"ata_smart_attributes":{"table":[{"id":177,"name":"Wear_Leveling_Count","value":99,"raw":{"value":46}}]}`, -1},
		{"NVMe at 0 percent wear", `"nvme_smart_health_information_log":{"percentage_used":0}`, 0},
		{"NVMe over rated endurance", `"nvme_smart_health_information_log":{"percentage_used":110}`, 110},
	} {
		t.Run(tc.name, func(t *testing.T) {
			smart, err := parseSmartctlData(`{"smartctl":{"exit_status":4},"smart_status":{"passed":true},`+tc.fields+"}", 512, true)
			if err != nil || smart.SmartStatus != "passed" {
				t.Fatalf("optional log failure must not hide a valid SMART status: %+v, %v", smart, err)
			}
			if tc.want < 0 {
				if smart.PercentageUsed != nil {
					t.Fatalf("unexpected endurance reading: %v", *smart.PercentageUsed)
				}
				return
			}
			if smart.PercentageUsed == nil || *smart.PercentageUsed != float64(tc.want) {
				t.Fatalf("got %+v, want %d%% used", smart, tc.want)
			}
			hdd := Disk{Rotational: true}
			hdd.applySmart(smart)
			out, err := json.Marshal(hdd)
			if err != nil || strings.Contains(string(out), "percentageUsed") {
				t.Fatalf("HDD reported a flash endurance estimate: %s, %v", out, err)
			}
		})
	}
}
