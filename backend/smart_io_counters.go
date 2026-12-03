package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Host writes and NAND writes are different counters. Prefer the standardized
// ATA general statistics page, then use units identified by smartctl's drive
// database. Attribute 241/246 alone does not identify a host write quantity.
func smartHostBytesWritten(data *smartctlOutput, logicalSectorSize int64) (*int64, string) {
	if nvme := data.NVMeSmartHealth; nvme != nil {
		return hostByteCounter(nvme.DataUnitsWritten, 512000, "512,000 B", "NVMe Data Units Written")
	}
	if stats := data.AtaDeviceStatistics; stats != nil && logicalSectorSize > 0 {
		for _, page := range stats.Pages {
			if page.Number != 1 {
				continue
			}
			for _, entry := range page.Table {
				// Offset 0x18 is Logical Sectors Written; 0x20 is a
				// command count and cannot be converted to transferred bytes.
				if entry.Offset == 0x18 && entry.Flags.Valid {
					if bytes, source := hostByteCounter(entry.Value, logicalSectorSize,
						fmt.Sprintf("%d B", logicalSectorSize), "ATA Logical Sectors Written"); bytes != nil {
						return bytes, source
					}
				}
			}
		}
	}
	if attributes := data.AtaSmartAttributes; attributes != nil {
		for _, attr := range attributes.Table {
			var unit int64
			var label string
			switch strings.ToLower(attr.Name) {
			case "host_writes_gib", "lifetime_writes_gib", "total_writes_gib":
				unit, label = 1<<30, "1 GiB"
			case "total_writes_gb":
				unit, label = 1_000_000_000, "1 GB"
			case "host_writes_32mib":
				unit, label = 32<<20, "32 MiB"
			case "total_lbas_written":
				// smartctl also uses this as its default name for unknown
				// attribute 241. It is not evidence of units on an unmatched drive.
				if data.InSmartctlDatabase != nil && !*data.InSmartctlDatabase {
					continue
				}
				unit, label = logicalSectorSize, fmt.Sprintf("%d B", logicalSectorSize)
			case "total_host_lba_written", "write_sectors_tot_ct":
				unit, label = logicalSectorSize, fmt.Sprintf("%d B", logicalSectorSize)
			default:
				// Unknown units, erase counts, I/O command counts and NAND
				// writes must not be presented as lifetime host writes.
				continue
			}
			if bytes, source := hostByteCounter(rawValueOf(&attr), unit, label,
				fmt.Sprintf("SMART %d %s", attr.ID, attr.Name)); bytes != nil {
				return bytes, source
			}
		}
	}
	return nil, ""
}

func hostByteCounter(value interface{}, unit int64, unitLabel, name string) (*int64, string) {
	count, ok := smartNonNegativeInteger(value)
	if !ok || unit <= 0 || count > math.MaxInt64/unit {
		return nil, ""
	}
	bytes := count * unit
	return &bytes, fmt.Sprintf("%s；原始值 %d × %s", name, count, unitLabel)
}

func smartNonNegativeInteger(value interface{}) (int64, bool) {
	var text string
	switch number := value.(type) {
	case json.Number:
		text = number.String()
	case string:
		text = strings.TrimSpace(number)
	case int64:
		return number, number >= 0
	case float64:
		if number >= 0 && number < float64(math.MaxInt64) && number == math.Trunc(number) {
			return int64(number), true
		}
		return 0, false
	default:
		return 0, false
	}
	count, err := strconv.ParseInt(text, 10, 64)
	return count, err == nil && count >= 0
}
