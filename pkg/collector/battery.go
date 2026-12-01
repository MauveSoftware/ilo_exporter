// SPDX-FileCopyrightText: (c) Mauve Mailorder Software GmbH & Co. KG, 2022. Licensed under [MIT](LICENSE) license.
//
// SPDX-License-Identifier: MIT

package collector

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/MauveSoftware/ilo_exporter/pkg/redfish"
)

const batteryPrefix = prefix + "chassis_battery_"

var (
	batteryLabels      = []string{"host", "index", "model", "serial_number"}
	batteryHealthyDesc = newDesc(batteryPrefix+"healthy", "Health status of the smart storage battery", batteryLabels...)
	batteryEnabledDesc = newDesc(batteryPrefix+"enabled", "Status of the smart storage battery", batteryLabels...)
)

// SmartStorageBattery is an HPE Smart Storage Battery reported in the OEM section of the chassis (iLO 5 and later)
type SmartStorageBattery struct {
	Index        int            `json:"Index"`
	Model        string         `json:"Model"`
	SerialNumber string         `json:"SerialNumber"`
	Status       redfish.Status `json:"Status"`
}

type batteryChassis struct {
	Oem struct {
		Hpe struct {
			SmartStorageBattery []SmartStorageBattery `json:"SmartStorageBattery"`
		} `json:"Hpe"`
	} `json:"Oem"`
}

func collectBattery(ctx context.Context, s *scrape) error {
	ch := batteryChassis{}
	if err := s.cl.Get(ctx, s.chassisPath, &ch); err != nil {
		s.checkStale(err)
		return fmt.Errorf("could not get chassis: %w", err)
	}

	for _, b := range ch.Oem.Hpe.SmartStorageBattery {
		if b.Status.IsAbsent() {
			continue
		}

		labels := []string{s.host, strconv.Itoa(b.Index), strings.TrimSpace(b.Model), b.SerialNumber}
		s.emit(batteryHealthyDesc, b.Status.HealthValue(), labels...)
		s.emit(batteryEnabledDesc, b.Status.EnabledValue(), labels...)
	}

	return nil
}
