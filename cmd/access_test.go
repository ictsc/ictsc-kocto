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

package main

import (
	"flag"
	"testing"

	"github.com/ictsc/ictsc-kocto/internal/accessnet"
)

func TestAccessFlags(t *testing.T) {
	for arg, valid := range map[string]bool{
		"--access-author-nameservers=bad":           false,
		"--access-team-nameservers=::1,::2,::3,::4": false,
		"--access-vlan-team-stride=0":               false,
		"--access-author-team=0":                    false,
		"--access-vlan-base=-1":                     false,
		"--access-team-nameservers=::1,1.1.1.1":     true,
	} {
		c := accessnet.DefaultConfig()
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		bindAccessFlags(fs, &c)
		if err := fs.Parse([]string{"--access-bridge=br0", arg}); err != nil {
			t.Fatal(err)
		}
		if (c.Validate() == nil) != valid {
			t.Error(arg)
		}
	}
}
