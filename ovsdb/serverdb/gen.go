// SPDX-FileCopyrightText: Copyright The libovsdb Contributors
// SPDX-License-Identifier: Apache-2.0

package serverdb

// server_model is a database model for the special _Server database that all
// ovsdb instances export. It reports back status of the server process itself.

//go:generate ../../bin/modelgen --go-header-file ../../boilerplate.go.txt --extended -p serverdb -o . _server.ovsschema
