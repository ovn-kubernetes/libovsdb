// SPDX-FileCopyrightText: Copyright The libovsdb Contributors
// SPDX-License-Identifier: Apache-2.0

package modelgen

import (
	"testing"
	"text/template"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
)

func TestGeneratorHeader(t *testing.T) {
	table := ovsdb.TableSchema{}
	schema := ovsdb.DatabaseSchema{Name: "TestDB", Tables: map[string]ovsdb.TableSchema{"TestTable": table}}
	for _, tc := range []struct {
		name string
		tmpl *template.Template
		data any
	}{
		{"table", NewTableTemplate(), GetTableTemplateData("testdb", "TestTable", &table)},
		{"database", NewDBTemplate(), GetDBTemplateData("testdb", schema)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plain, err := NewGenerator()
			require.NoError(t, err)
			original, err := plain.Format(tc.tmpl, tc.data)
			require.NoError(t, err)
			require.Contains(t, string(original), "DO NOT EDIT.")

			withHeader, err := NewGenerator(WithGoHeader("// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors\n// SPDX-License-Identifier: Apache-2.0\n"))
			require.NoError(t, err)
			output, err := withHeader.Format(tc.tmpl, tc.data)
			require.NoError(t, err)
			require.Equal(t, "// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors\n// SPDX-License-Identifier: Apache-2.0\n\n"+string(original), string(output))
		})
	}
}
