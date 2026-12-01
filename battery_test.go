// SPDX-FileCopyrightText: (c) Mauve Mailorder Software GmbH & Co. KG, 2022. Licensed under [MIT](LICENSE) license.
//
// SPDX-License-Identifier: MIT

package main

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/MauveSoftware/ilo_exporter/internal/fakeilo"
)

var batteryLine = regexp.MustCompile(`(?m)^(ilo_chassis_battery_\w+)\{host="[^"]*",index="([^"]*)",model="([^"]*)",serial_number="([^"]*)"\} (\S+)$`)

func TestSmartStorageBattery(t *testing.T) {
	chassis := `"Oem": {"Hpe": {"SmartStorageBattery": [
		{"Index": 1, "Model": "875241-B21", "SerialNumber": "6WQXK0EWYCD5QD", "Status": {"Health": "OK", "State": "Enabled"}},
		{"Index": 2, "Model": "875241-B21", "SerialNumber": "", "Status": {"State": "Absent"}},
		{"Index": 3, "Model": "P02377-B21 ", "SerialNumber": "FAILED001", "Status": {"Health": "Critical", "State": "Disabled"}}
	]}}`

	srv := fakeilo.New(t, writeMockup(t, chassisMockup(chassis, nil)))
	body := scrape(t, newTestExporter(t), srv.Host())

	var got []string
	for _, m := range batteryLine.FindAllStringSubmatch(body, -1) {
		got = append(got, strings.Join(m[1:], " "))
	}
	slices.Sort(got)

	want := []string{
		"ilo_chassis_battery_enabled 1 875241-B21 6WQXK0EWYCD5QD 1",
		"ilo_chassis_battery_enabled 3 P02377-B21 FAILED001 0",
		"ilo_chassis_battery_healthy 1 875241-B21 6WQXK0EWYCD5QD 1",
		"ilo_chassis_battery_healthy 3 P02377-B21 FAILED001 0",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got battery metrics:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(body, `ilo_scrape_collector_success{collector="battery",host=`) {
		t.Error("expected success metric for the battery collector")
	}
}
