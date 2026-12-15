/*
Copyright 2026 HIRO Adaptive Orchestrator.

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

package schedulerplugin

import "testing"

func TestFrameworkScore(t *testing.T) {
	cases := []struct {
		name string
		in   float64
		want int64
	}{
		{"a whole score is kept", 53, 53},
		{"rounded up, so close scores don't tie", 7.99, 8},
		{"rounded down", 7.27, 7},
		{"below 0 is clamped", -5, 0},
		{"above 100 is clamped", 150, 100},
	}
	for _, c := range cases {
		if got := frameworkScore(c.in); got != c.want {
			t.Errorf("%s: frameworkScore(%v) = %d, want %d", c.name, c.in, got, c.want)
		}
	}
}
