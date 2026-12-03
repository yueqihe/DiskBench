package main

import (
	"testing"
)

func TestHostWritesRespectReportedUnitsAndStandardStatistics(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		sector, want int64
	}{
		{
			name: "Kingston A400 uses GiB rather than 512-byte sectors",
			fields: `"model_name":"KINGSTON SA400S37240G","firmware_version":"SBFK71B1",
			"ata_smart_attributes":{"table":[
			{"id":241,"name":"Lifetime_Writes_GiB","raw":{"value":6000}},
			{"id":246,"name":"Total_Erase_Count","raw":{"value":200}}]}`,
			sector: 512, want: 6000 * (1 << 30),
		},
		{
			name: "SSD writes in 32 MiB units",
			fields: `"ata_smart_attributes":{"table":[
			{"id":225,"name":"Host_Writes_32MiB","raw":{"value":1000}}]}`,
			sector: 512, want: 1000 * (32 << 20),
		},
		{
			name: "decimal GB differs from GiB",
			fields: `"ata_smart_attributes":{"table":[
			{"id":241,"name":"Total_Writes_GB","raw":{"value":"6000"}}]}`,
			sector: 512, want: 6_000_000_000_000,
		},
		{
			name: "Crucial host LBA counter is attribute 246",
			fields: `"ata_smart_attributes":{"table":[
			{"id":246,"name":"Total_LBAs_Written","raw":{"value":2000000000}}]}`,
			sector: 512, want: 1_024_000_000_000,
		},
		{
			name: "standard statistics take precedence over vendor attributes",
			fields: `"ata_device_statistics":{"pages":[{"number":1,"table":[
			{"offset":24,"flags":{"valid":true},"value":2000000000}]}]},
			"ata_smart_attributes":{"table":[
			{"id":241,"name":"Lifetime_Writes_GiB","raw":{"value":1}}]}`,
			sector: 4096, want: 8_192_000_000_000,
		},
		{
			name: "undefined standard count falls back to named attribute",
			fields: `"ata_device_statistics":{"pages":[{"number":1,"table":[
			{"offset":24,"flags":{"valid":false},"value":0}]}]},
			"ata_smart_attributes":{"table":[
			{"id":241,"name":"Host_Writes_GiB","raw":{"value":2}}]}`,
			sector: 512, want: 2 * (1 << 30),
		},
		{
			name: "genuine zero is a known value",
			fields: `"ata_device_statistics":{"pages":[{"number":1,"table":[
			{"offset":24,"flags":{"valid":true},"value":0}]}]}`,
			sector: 512, want: 0,
		},
		{
			name: "large counters retain integer precision",
			fields: `"ata_smart_attributes":{"table":[
			{"id":241,"name":"Total_LBAs_Written","raw":{"value":9007199254740993}}]}`,
			sector: 512, want: (1<<53 + 1) * 512,
		},
		{
			name:   "NVMe data units remain 512000 bytes on 4Kn devices",
			fields: `"nvme_smart_health_information_log":{"data_units_written":6000}`,
			sector: 4096, want: 6000 * 512000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			smart, err := parseSmartctlJson(`{"smartctl":{"exit_status":0},`+tc.fields+`}`, tc.sector)
			if err != nil || smart.BytesWritten == nil || *smart.BytesWritten != tc.want {
				t.Fatalf("host writes = %+v, want %d bytes; err=%v", smart, tc.want, err)
			}
			if smart.BytesWrittenSource == "" {
				t.Fatal("the reported counter and unit should be available for inspection")
			}
		})
	}
}

func TestUnknownOrInvalidWriteCountersDoNotBecomeHostWrites(t *testing.T) {
	for _, fields := range []string{
		`"ata_smart_attributes":{"table":[{"id":241,"name":"Host_Writes","raw":{"value":6000}}]}`,
		`"ata_smart_attributes":{"table":[{"id":246,"name":"Total_Erase_Count","raw":{"value":6000}}]}`,
		`"ata_smart_attributes":{"table":[{"id":241,"name":"Nand_Sectors_Written","raw":{"value":6000}}]}`,
		`"ata_smart_attributes":{"table":[{"id":242,"name":"Lifetime_Reads_GiB","raw":{"value":6000}}]}`,
		`"ata_smart_attributes":{"table":[{"id":241,"raw":{"value":6000}}]}`,
		`"in_smartctl_database":false,"ata_smart_attributes":{"table":[{"id":241,"name":"Total_LBAs_Written","raw":{"value":6000}}]}`,
		`"ata_device_statistics":{"pages":[{"number":1,"table":[{"offset":32,"flags":{"valid":true},"value":6000}]}]}`,
		`"nvme_smart_health_information_log":{"data_units_written":-1}`,
		`"nvme_smart_health_information_log":{"data_units_written":0.5}`,
		`"nvme_smart_health_information_log":{"data_units_written":9223372036854775807}`,
		`"nvme_smart_health_information_log":{"data_units_written":"NaN"}`,
		`"nvme_smart_health_information_log":{"data_units_written":"18446744073709551616"}`,
	} {
		smart, err := parseSmartctlJson(`{"smartctl":{"exit_status":0},`+fields+`}`, 512)
		if err != nil || smart.BytesWritten != nil || smart.BytesWrittenSource != "" {
			t.Fatalf("invalid or ambiguous counter was exposed: %s: %+v, %v", fields, smart, err)
		}
	}
}
