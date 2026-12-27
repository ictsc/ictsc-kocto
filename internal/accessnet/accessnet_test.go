/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package accessnet

import (
	"math"
	"testing"
)

func testConfig() Config {
	c := DefaultConfig()
	c.Bridge = "br-clab-uplink"
	return c
}

func TestAttach(t *testing.T) {
	tenPerTeam := testConfig()
	tenPerTeam.VLANBase, tenPerTeam.VLANTeamStride = 300, 10
	for _, tt := range []struct {
		name                 string
		config               Config
		problem, team, index int
		vlan                 int
		address, gateway     string
	}{
		{"team 1", testConfig(), 10, 1, 0, 1110, "192.168.10.1/24", "192.168.10.254"},
		{"second entry", testConfig(), 10, 1, 1, 1110, "192.168.10.2/24", "192.168.10.254"},
		{"another team keeps the address", testConfig(), 10, 2, 0, 1210, "192.168.10.1/24", "192.168.10.254"},
		{"authoring", testConfig(), 10, 20, 0, 3010, "192.168.10.1/24", "192.168.10.254"},
		{"single-digit problem", testConfig(), 1, 15, 0, 2501, "192.168.1.1/24", "192.168.1.254"},
		{"highest VLAN", testConfig(), 94, 30, 0, 4094, "192.168.94.1/24", "192.168.94.254"},
		{"last host", testConfig(), 10, 1, 252, 1110, "192.168.10.253/24", "192.168.10.254"},
		{"one-digit problem scheme", tenPerTeam, 5, 1, 0, 315, "192.168.5.1/24", "192.168.5.254"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.config.Attach(tt.problem, tt.team, tt.index)
			if err != nil {
				t.Fatal(err)
			}
			if got.VLAN != tt.vlan || got.Address.String() != tt.address || got.Gateway.String() != tt.gateway {
				t.Fatalf("got %d %s %s", got.VLAN, got.Address, got.Gateway)
			}
		})
	}
}

func TestAttachRejects(t *testing.T) {
	wide := testConfig()
	wide.VLANBase, wide.VLANTeamStride = 0, 1000
	for _, tt := range []struct {
		name                 string
		config               Config
		problem, team, index int
	}{
		{"problem 0", testConfig(), 0, 1, 0},
		{"problem overlapping the next team", testConfig(), 100, 1, 0},
		{"problem outside the IPv4 octet", wide, 256, 1, 0},
		{"team 0", testConfig(), 10, 0, 0},
		{"VLAN above the limit", testConfig(), 95, 30, 0},
		{"overflowing team", testConfig(), 10, math.MaxInt, 0},
		{"negative index", testConfig(), 10, 1, -1},
		{"gateway address", testConfig(), 10, 1, 253},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := tt.config.Attach(tt.problem, tt.team, tt.index); err == nil {
				t.Fatalf("accepted as %+v", got)
			}
		})
	}
}

func TestVLANsAreUnique(t *testing.T) {
	c, seen := testConfig(), map[int]bool{}
	for team := 1; team <= 29; team++ {
		for problem := 1; problem <= 99; problem++ {
			got, err := c.Attach(problem, team, 0)
			if err != nil {
				t.Fatal(err)
			}
			if seen[got.VLAN] {
				t.Fatalf("VLAN %d is shared", got.VLAN)
			}
			seen[got.VLAN] = true
		}
	}
}

func TestValidate(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*Config)
		valid  bool
	}{
		{"default", func(*Config) {}, true},
		{"disabled", func(c *Config) { *c = Config{} }, true},
		{"long bridge name", func(c *Config) { c.Bridge = "br-clab-uplink-1" }, false},
		{"bridge path", func(c *Config) { c.Bridge = "br/uplink" }, false},
		{"negative base", func(c *Config) { c.VLANBase = -1 }, false},
		{"zero stride", func(c *Config) { c.VLANTeamStride = 0 }, false},
		{"overflowing stride", func(c *Config) { c.VLANTeamStride = math.MaxInt }, false},
		{"no author team", func(c *Config) { c.AuthorTeam = 0 }, false},
		{"author team above the VLAN limit", func(c *Config) { c.AuthorTeam = 31 }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := testConfig()
			tt.change(&c)
			if err := c.Validate(); (err == nil) != tt.valid {
				t.Fatalf("Validate() = %v", err)
			}
		})
	}
}

func TestValidateTeams(t *testing.T) {
	for _, tt := range []struct {
		name  string
		teams []int
		valid bool
	}{
		{"distinct", []int{1, 2, 21}, true},
		{"duplicate", []int{1, 2, 1}, false},
		{"author team", []int{1, 20}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := testConfig().ValidateTeams(tt.teams); (err == nil) != tt.valid {
				t.Fatalf("ValidateTeams() = %v", err)
			}
		})
	}
}

func TestNIC(t *testing.T) {
	if index, host := NIC(1); index != 102 || host != "eno102" {
		t.Fatalf("got %d, %s", index, host)
	}
}

func TestMAC(t *testing.T) {
	for index, want := range map[int]string{0: "02:00:00:00:00:01", 252: "02:00:00:00:00:fd"} {
		if got := MAC(index); got != want {
			t.Errorf("MAC(%d) = %s, want %s", index, got, want)
		}
	}
}
