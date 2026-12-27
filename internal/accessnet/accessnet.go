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

// Package accessnetは、問題番号とチーム番号から参加者向けネットワークの値を決める。
// VLANとアドレスの決まりはここだけに置く。
package accessnet

import (
	"fmt"
	"net/netip"
	"regexp"
)

const (
	maxVLAN = 4094
	// ホスト番号254はゲートウェイが使う。
	gatewayHost = 254
	// 問題番号はIPv4の3オクテット目になる。
	maxProblem = 255
)

// Linuxのインターフェース名は15文字までに限られる。
var bridgeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)

type Config struct {
	// Bridgeは参加者向けVLANを通すノード上のブリッジ名。空ならNICを付けない。
	Bridge                             string
	AuthorNameservers, TeamNameservers []string
	// AuthorTeamは作問VMが使うチーム番号。
	AuthorTeam int
	// VLAN IDは VLANBase + チーム番号*VLANTeamStride + 問題番号 で決まる。
	VLANBase       int
	VLANTeamStride int
}

type Attachment struct {
	VLAN    int
	Address netip.Prefix
	Gateway netip.Addr
}

// DefaultConfigは、VLAN IDが[チーム番号+10][問題番号2桁]になる設定を返す。
func DefaultConfig() Config {
	return Config{AuthorNameservers: []string{"1.1.1.1"}, AuthorTeam: 20, VLANBase: 1000, VLANTeamStride: 100}
}

func (c Config) Enabled() bool { return c.Bridge != "" }

func (c Config) Validate() error {
	if !c.Enabled() {
		return nil
	}
	if len(c.AuthorNameservers) == 0 {
		return fmt.Errorf("author nameservers are required")
	}
	for _, servers := range [][]string{c.AuthorNameservers, c.TeamNameservers} {
		if len(servers) > 3 {
			return fmt.Errorf("at most three nameservers are allowed")
		}
		for _, server := range servers {
			if ip, err := netip.ParseAddr(server); err != nil || ip.Zone() != "" {
				return fmt.Errorf("invalid nameserver %q", server)
			}
		}
	}
	if !bridgeName.MatchString(c.Bridge) {
		return fmt.Errorf("invalid bridge name %q", c.Bridge)
	}
	if c.VLANBase < 0 || c.VLANBase > maxVLAN {
		return fmt.Errorf("VLAN base %d must be between 0 and %d", c.VLANBase, maxVLAN)
	}
	if c.VLANTeamStride < 2 || c.VLANTeamStride > maxVLAN {
		return fmt.Errorf("VLAN team stride %d must be between 2 and %d", c.VLANTeamStride, maxVLAN)
	}
	if _, err := c.vlan(1, c.AuthorTeam); err != nil {
		return fmt.Errorf("author team: %w", err)
	}
	return nil
}

// Attachは、VLANだけをチームごとに変え、アドレスとゲートウェイは全チームで同じにする。
func (c Config) Attach(problem, team, index int) (Attachment, error) {
	vlan, err := c.vlan(problem, team)
	if err != nil {
		return Attachment{}, err
	}
	host := index + 1
	if host < 1 || host >= gatewayHost {
		return Attachment{}, fmt.Errorf("access supports at most %d entries", gatewayHost-1)
	}
	subnet := [4]byte{192, 168, byte(problem), byte(host)}
	gateway := subnet
	gateway[3] = gatewayHost
	return Attachment{
		VLAN:    vlan,
		Address: netip.PrefixFrom(netip.AddrFrom4(subnet), 24),
		Gateway: netip.AddrFrom4(gateway),
	}, nil
}

// ValidateTeamsは、参加チームの番号が重複せず、作問用の番号とも重ならないことを確かめる。
func (c Config) ValidateTeams(teams []int) error {
	seen := make(map[int]struct{}, len(teams))
	for _, team := range teams {
		if team == c.AuthorTeam {
			return fmt.Errorf("team number %d is reserved for authoring", team)
		}
		if _, ok := seen[team]; ok {
			return fmt.Errorf("team number %d is used more than once", team)
		}
		seen[team] = struct{}{}
	}
	return nil
}

func (c Config) vlan(problem, team int) (int, error) {
	// 問題番号がstride以上だと、別のチームのVLANと重なる。
	if limit := min(c.VLANTeamStride-1, maxProblem); problem < 1 || problem > limit {
		return 0, fmt.Errorf("problem number %d must be between 1 and %d", problem, limit)
	}
	// 上限を先に確かめ、掛け算のあふれを防ぐ。
	if team < 1 || team > maxVLAN {
		return 0, fmt.Errorf("team number %d must be between 1 and %d", team, maxVLAN)
	}
	vlan := c.VLANBase + team*c.VLANTeamStride + problem
	if vlan > maxVLAN {
		return 0, fmt.Errorf("team %d and problem %d need VLAN %d, above the limit of %d", team, problem, vlan, maxVLAN)
	}
	return vlan, nil
}

// VMのACPIインデックスがNなら、ゲスト内のインターフェース名はenoNになる。
func NIC(index int) (acpiIndex int, hostInterface string) {
	acpiIndex = 101 + index
	return acpiIndex, fmt.Sprintf("eno%d", acpiIndex)
}

// MACは、VMのNICとcontainerlabのノードの両方に付ける。KubeVirtのDHCPはVMのNICと同じMACにだけ答える。
// トポロジーは全チームで共通なので、チームや問題では変えない。
func MAC(index int) string {
	return fmt.Sprintf("02:00:00:00:00:%02x", index+1)
}
