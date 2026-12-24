// SPDX-FileCopyrightText: Copyright The libovsdb Contributors
// SPDX-License-Identifier: Apache-2.0

package ovsdb

import "testing"

func TestUUIDIsNamed(t *testing.T) {
	tests := []struct {
		name string
		uuid string
		want bool
	}{
		{
			"named",
			"foo",
			true,
		},
		{
			"named",
			aUUID0,
			false,
		},
		{
			"empty",
			"",
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsNamedUUID(tt.uuid); got != tt.want {
				t.Errorf("UUID.Named() = %v, want %v", got, tt.want)
			}
		})
	}
}
