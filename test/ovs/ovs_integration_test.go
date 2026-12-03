package ovs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"github.com/ory/dockertest/v3"
	"github.com/ory/dockertest/v3/docker"
	"github.com/ovn-kubernetes/libovsdb/cache"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/database/inmemory"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/ovn-kubernetes/libovsdb/server"
	"github.com/stretchr/testify/suite"
)

// OVSIntegrationSuite runs the same tests against either OVS or the in-tree server.
type OVSIntegrationSuite struct {
	suite.Suite
	inMemory                    bool
	endpoint                    string
	pool                        *dockertest.Pool
	resource                    *dockertest.Resource
	server                      *server.OvsdbServer
	rootInitialized             bool
	clientWithoutInactvityCheck client.Client
	clientWithInactivityCheck   client.Client
}

func (suite *OVSIntegrationSuite) SetupSuite() {
	suite.inMemory = os.Getenv("IN_MEMORY_DATABASE") == "1"
	if suite.inMemory {
		suite.startInMemoryServer()
		return
	}

	var err error
	suite.pool, err = dockertest.NewPool("")
	suite.Require().NoError(err)

	tag := os.Getenv("OVS_VERSION")
	if tag == "" {
		tag = "latest"
	}

	options := &dockertest.RunOptions{
		Repository:   "ghcr.io/ovn-kubernetes/ovs",
		Tag:          tag,
		ExposedPorts: []string{"6640/tcp"},
		PortBindings: map[docker.Port][]docker.PortBinding{
			"6640/tcp": {{HostPort: "56640"}},
		},
		Tty: true,
	}
	hostConfig := func(config *docker.HostConfig) {
		config.AutoRemove = true
		config.RestartPolicy = docker.RestartPolicy{Name: "no"}
	}

	suite.resource, err = suite.pool.RunWithOptions(options, hostConfig)
	suite.Require().NoError(err)
	suite.endpoint = "tcp::56640"

	// Resource.Expire starts StopContainer immediately with a grace period,
	// leaving the container in a stopping state during the restart test. Use
	// an actual delayed cleanup instead, cancelled after normal suite teardown.
	expiry := time.AfterFunc(90*time.Second, func() {
		_ = suite.pool.Purge(suite.resource)
	})
	suite.T().Cleanup(func() { expiry.Stop() })

	// Let the container initialize its database before attempting a connection.
	time.Sleep(5 * time.Second)
}

func (suite *OVSIntegrationSuite) startInMemoryServer() {
	schemaFile, err := os.Open(filepath.Join("..", "..", "example", "vswitchd", "ovs.ovsschema"))
	suite.Require().NoError(err)
	defer schemaFile.Close()
	schema, err := ovsdb.SchemaFromFile(schemaFile)
	suite.Require().NoError(err)

	dbModel, errs := model.NewDatabaseModel(schema, defDB)
	suite.Require().Empty(errs)
	logger := logr.Discard()
	db := inmemory.NewDatabase(map[string]model.ClientDBModel{"Open_vSwitch": defDB}, &logger)
	suite.server, err = server.NewOvsdbServer(db, &logger, dbModel)
	suite.Require().NoError(err)

	socket := filepath.Join(suite.T().TempDir(), "ovsdb.sock")
	suite.endpoint = "unix:" + socket
	go func() {
		if err := suite.server.Serve("unix", socket); err != nil {
			suite.T().Error(err)
		}
	}()
	suite.Require().Eventually(suite.server.Ready, time.Second, 10*time.Millisecond)
}

func (suite *OVSIntegrationSuite) SetupTest() {
	if suite.clientWithoutInactvityCheck != nil {
		suite.clientWithoutInactvityCheck.Close()
	}
	if suite.clientWithInactivityCheck != nil {
		suite.clientWithInactivityCheck.Close()
	}

	var lastErr error
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if err := suite.connectClients(); err != nil {
			lastErr = err
			continue
		}
		lastErr = nil
		break
	}
	suite.Require().NoError(lastErr)

	if suite.inMemory {
		suite.ensureRootRow()
	}

	_, err := suite.clientWithoutInactvityCheck.Monitor(context.TODO(),
		suite.clientWithoutInactvityCheck.NewMonitor(
			client.WithTable(&ovsType{}),
			client.WithTable(&bridgeType{}),
		),
	)
	suite.Require().NoError(err)
}

func (suite *OVSIntegrationSuite) connectClients() error {
	options := []client.Option{client.WithEndpoint(suite.endpoint)}
	if !suite.inMemory {
		options = append(options, client.WithLeaderOnly(true))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	ovs, err := client.NewOVSDBClient(defDB, options...)
	if err != nil {
		return err
	}
	if err := ovs.Connect(ctx); err != nil {
		ovs.Close()
		return err
	}

	inactivityOptions := append([]client.Option{}, options...)
	inactivityOptions = append(inactivityOptions,
		client.WithInactivityCheck(2*time.Second, time.Second, &backoff.ZeroBackOff{}))
	ovs2, err := client.NewOVSDBClient(defDB, inactivityOptions...)
	if err != nil {
		ovs.Close()
		return err
	}
	if err := ovs2.Connect(ctx); err != nil {
		ovs.Close()
		ovs2.Close()
		return err
	}

	suite.clientWithoutInactvityCheck = ovs
	suite.clientWithInactivityCheck = ovs2
	return nil
}

func (suite *OVSIntegrationSuite) ensureRootRow() {
	if suite.rootInitialized {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ops := []ovsdb.Operation{{Op: ovsdb.OperationInsert, Table: "Open_vSwitch", Row: ovsdb.Row{}}}
	results, err := suite.clientWithoutInactvityCheck.Transact(ctx, ops...)
	suite.Require().NoError(err)
	_, err = ovsdb.CheckOperationResults(results, ops)
	suite.Require().NoError(err)
	suite.rootInitialized = true
}

// TearDownTest runs after each test case
func (suite *OVSIntegrationSuite) TearDownTest() {
	t := suite.T()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Dynamically find all existing bridges to clean up their root reference
	// OVSDB garbage collection should handle deleting the actual rows afterwards.

	// List all current bridges
	allBridges := []*bridgeType{}
	err := suite.clientWithoutInactvityCheck.List(ctx, &allBridges)
	if err != nil {
		t.Logf("TearDownTest: Failed to list bridges for cleanup: %v", err)
		return
	}

	if len(allBridges) == 0 {
		return
	}

	bridgesToRemoveFromOVS := make([]string, 0, len(allBridges))
	for _, br := range allBridges {
		if br.UUID != "" { // Ensure we have a valid UUID
			bridgesToRemoveFromOVS = append(bridgesToRemoveFromOVS, br.UUID)
		}
	}

	// Get OVS row first to remove bridge references from it
	ovsRows := []*ovsType{}
	err = suite.clientWithoutInactvityCheck.WhereCache(func(*ovsType) bool { return true }).List(ctx, &ovsRows)
	if err != nil {
		t.Logf("TearDownTest: Failed to get OVS row: %v", err)
		return // Cannot proceed without OVS row
	}
	if len(ovsRows) == 0 {
		t.Logf("TearDownTest: No OVS row found to clean up.")
		return
	}
	ovsRow := ovsRows[0]

	// If we found bridges to remove from the OVS table, create and execute the mutate op
	if len(bridgesToRemoveFromOVS) > 0 {
		mutateOp, err := suite.clientWithoutInactvityCheck.Where(ovsRow).Mutate(ovsRow, model.Mutation{
			Field:   &ovsRow.Bridges,
			Mutator: ovsdb.MutateOperationDelete,
			Value:   bridgesToRemoveFromOVS,
		})
		if err != nil {
			t.Logf("TearDownTest: Failed to create mutate op to remove bridges (%v) from OVS row: %v", bridgesToRemoveFromOVS, err)
			return // Cannot proceed if mutate op creation fails
		}

		// Execute cleanup transaction
		reply, err := suite.clientWithoutInactvityCheck.Transact(ctx, mutateOp...)
		if err != nil {
			t.Logf("TearDownTest: Cleanup transaction failed: %v", err)
		} else {
			_, err := ovsdb.CheckOperationResults(reply, mutateOp)
			if err != nil {
				t.Logf("TearDownTest: Errors in cleanup transaction results: %v", err)
			}
		}
	} else {
		t.Logf("TearDownTest: No bridge UUIDs found to remove from OVS row (this might happen if List returned bridges with empty UUIDs).")
	}
}

func (suite *OVSIntegrationSuite) TearDownSuite() {
	if suite.clientWithoutInactvityCheck != nil {
		suite.clientWithoutInactvityCheck.Close()
		suite.clientWithoutInactvityCheck = nil
	}
	if suite.clientWithInactivityCheck != nil {
		suite.clientWithInactivityCheck.Close()
		suite.clientWithInactivityCheck = nil
	}
	if suite.pool != nil && suite.resource != nil {
		suite.Require().NoError(suite.pool.Purge(suite.resource))
	}
	if suite.server != nil {
		suite.server.Close()
	}
}

func TestOVSIntegrationTestSuite(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	suite.Run(t, new(OVSIntegrationSuite))
}

type BridgeFailMode = string

var (
	BridgeFailModeStandalone BridgeFailMode = "standalone"
	BridgeFailModeSecure     BridgeFailMode = "secure"
)

// bridgeType is the simplified ORM model of the Bridge table
type bridgeType struct {
	UUID         string            `ovsdb:"_uuid"`
	Name         string            `ovsdb:"name"`
	DatapathType string            `ovsdb:"datapath_type"`
	OtherConfig  map[string]string `ovsdb:"other_config"`
	ExternalIDs  map[string]string `ovsdb:"external_ids"`
	Ports        []string          `ovsdb:"ports"`
	Status       map[string]string `ovsdb:"status"`
	FailMode     *BridgeFailMode   `ovsdb:"fail_mode" validate:"omitempty,oneof='standalone' 'secure'"`
	IPFIX        *string           `ovsdb:"ipfix"`
	DatapathID   *string           `ovsdb:"datapath_id"`
	Mirrors      []string          `ovsdb:"mirrors"`
}

// ovsType is the ORM model of the OVS table
type ovsType struct {
	UUID            string            `ovsdb:"_uuid"`
	Bridges         []string          `ovsdb:"bridges"`
	CurCfg          int               `ovsdb:"cur_cfg"`
	DatapathTypes   []string          `ovsdb:"datapath_types"`
	Datapaths       map[string]string `ovsdb:"datapaths"`
	DbVersion       *string           `ovsdb:"db_version"`
	DpdkInitialized bool              `ovsdb:"dpdk_initialized"`
	DpdkVersion     *string           `ovsdb:"dpdk_version"`
	ExternalIDs     map[string]string `ovsdb:"external_ids"`
	IfaceTypes      []string          `ovsdb:"iface_types"`
	ManagerOptions  []string          `ovsdb:"manager_options"`
	NextCfg         int               `ovsdb:"next_cfg"`
	OtherConfig     map[string]string `ovsdb:"other_config"`
	OVSVersion      *string           `ovsdb:"ovs_version"`
	SSL             *string           `ovsdb:"ssl"`
	Statistics      map[string]string `ovsdb:"statistics"`
	SystemType      *string           `ovsdb:"system_type"`
	SystemVersion   *string           `ovsdb:"system_version"`
}

// ipfixType is a simplified ORM model for the IPFIX table
type ipfixType struct {
	UUID    string   `ovsdb:"_uuid"`
	Targets []string `ovsdb:"targets" validate:"min=0"`
}

// queueType is the simplified ORM model of the Queue table
type queueType struct {
	UUID string `ovsdb:"_uuid"`
	DSCP *int   `ovsdb:"dscp" validate:"omitempty,min=0,max=63"`
}

type portType struct {
	UUID       string   `ovsdb:"_uuid"`
	Name       string   `ovsdb:"name"`
	Interfaces []string `ovsdb:"interfaces" validate:"min=1"`
}

type interfaceType struct {
	UUID string `ovsdb:"_uuid"`
	Name string `ovsdb:"name"`
}

type mirrorType struct {
	UUID          string   `ovsdb:"_uuid"`
	Name          string   `ovsdb:"name"`
	SelectSrcPort []string `ovsdb:"select_src_port" validate:"min=0"`
}

var defDB, _ = model.NewClientDBModel("Open_vSwitch", map[string]model.Model{
	"Open_vSwitch": &ovsType{},
	"Bridge":       &bridgeType{},
	"IPFIX":        &ipfixType{},
	"Queue":        &queueType{},
	"Port":         &portType{},
	"Mirror":       &mirrorType{},
	"Interface":    &interfaceType{},
})

// watchBridgeAdds never blocks the cache worker, including during snapshot replay.
func (suite *OVSIntegrationSuite) watchBridgeAdds(c client.Client, prefix string) <-chan *bridgeType {
	added := make(chan *bridgeType, 16)
	c.Cache().AddEventHandler(&cache.EventHandlerFuncs{
		AddFunc: func(_ string, m model.Model) {
			br, ok := m.(*bridgeType)
			if !ok || !strings.HasPrefix(br.Name, prefix) {
				return
			}
			select {
			case added <- br:
			default:
			}
		},
	})
	return added
}

func (suite *OVSIntegrationSuite) requireBridgeAdd(added <-chan *bridgeType, name string) *bridgeType {
	suite.T().Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case br := <-added:
			if br.Name == name {
				return br
			}
		case <-timer.C:
			suite.T().Fatalf("timed out waiting for bridge %s", name)
			return nil
		}
	}
}

func (suite *OVSIntegrationSuite) requireDisconnect(notification <-chan struct{}) {
	suite.T().Helper()
	select {
	case <-notification:
	case <-time.After(5 * time.Second):
		suite.T().Fatal("expected a disconnect notification but didn't receive one")
	}
}

func (suite *OVSIntegrationSuite) TestConnectReconnect() {
	c := suite.clientWithoutInactvityCheck
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	suite.Require().True(c.Connected())
	suite.Require().NoError(c.Echo(ctx))

	added := suite.watchBridgeAdds(c, "br-discoreco")
	bridgeUUID, err := suite.createBridge("br-discoreco", nil, nil)
	suite.Require().NoError(err)
	suite.requireBridgeAdd(added, "br-discoreco")

	// Connecting an already connected client is idempotent.
	suite.Require().NoError(c.Connect(ctx))
	notification := c.DisconnectNotify()
	c.Disconnect()
	suite.requireDisconnect(notification)
	suite.Require().False(c.Connected())
	suite.Require().ErrorIs(c.Echo(ctx), client.ErrNotConnected)

	// Connect restores existing monitors before returning. Do not register an
	// overlapping monitor or expect the restored cache to be empty.
	suite.Require().NoError(c.Connect(ctx))
	suite.Require().True(c.Connected())
	br := &bridgeType{UUID: bridgeUUID}
	suite.Require().NoError(c.Get(ctx, br))
	suite.Equal("br-discoreco", br.Name)
	suite.Require().NoError(c.Echo(ctx))

	// The original monitor and its event handler must still receive new rows.
	uuid, err := suite.createBridge("br-discoreco-after", nil, nil)
	suite.Require().NoError(err)
	suite.Equal(uuid, suite.requireBridgeAdd(added, "br-discoreco-after").UUID)
	suite.Require().NoError(c.Get(ctx, &bridgeType{UUID: uuid}))
}

func (suite *OVSIntegrationSuite) TestWithInactivityCheck() {
	c := suite.clientWithInactivityCheck
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	suite.Require().True(c.Connected())
	suite.Require().NoError(c.Echo(ctx))

	_, err := c.Monitor(ctx, c.NewMonitor(client.WithTable(&bridgeType{})))
	suite.Require().NoError(err)
	added := suite.watchBridgeAdds(c, "inactivity-")
	bridgeUUID, err := suite.createBridge("inactivity-before", nil, nil)
	suite.Require().NoError(err)
	suite.requireBridgeAdd(added, "inactivity-before")

	// Inactivity checking enables automatic reconnect after Disconnect.
	c.Disconnect()
	suite.Require().Eventually(c.Connected, 5*time.Second, 10*time.Millisecond)
	err = c.SetOption(client.WithReconnect(2*time.Second, &backoff.ZeroBackOff{}))
	suite.Require().Error(err, "cannot reconfigure a connected client")
	suite.Require().NoError(c.Connect(ctx))
	br := &bridgeType{UUID: bridgeUUID}
	suite.Require().NoError(c.Get(ctx, br))
	suite.Equal("inactivity-before", br.Name)
	suite.Require().NoError(c.Echo(ctx))

	// Close must stop automatic reconnect, not recreate this client's workers.
	notification := c.DisconnectNotify()
	c.Close()
	suite.requireDisconnect(notification)
	suite.Require().False(c.Connected())
	suite.Require().ErrorIs(c.Connect(ctx), client.ErrClosed)
	suite.Require().ErrorIs(c.Echo(ctx), client.ErrNotConnected)
	// The other client remains open for TearDownTest to clean up the database.
}

func (suite *OVSIntegrationSuite) TestWithReconnect() {
	c := suite.clientWithoutInactvityCheck
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	suite.Require().True(c.Connected())
	suite.Require().NoError(c.Echo(ctx))

	added := suite.watchBridgeAdds(c, "recon-")
	bridgeUUID, err := suite.createBridge("recon-before", nil, nil)
	suite.Require().NoError(err)
	suite.requireBridgeAdd(added, "recon-before")

	c.Disconnect()
	suite.Require().Eventually(func() bool { return !c.Connected() }, 5*time.Second, 10*time.Millisecond)
	err = c.SetOption(client.WithReconnect(2*time.Second, &backoff.ZeroBackOff{}))
	suite.Require().NoError(err)
	suite.Require().NoError(c.Connect(ctx))
	suite.Require().NoError(c.Connect(ctx), "Connect must be idempotent")
	br := &bridgeType{UUID: bridgeUUID}
	suite.Require().NoError(c.Get(ctx, br))
	suite.Equal("recon-before", br.Name)

	if !suite.inMemory {
		// A successful echo after the container restarts proves the client
		// has a usable replacement connection.
		err = suite.pool.Client.RestartContainer(suite.resource.Container.ID, 0)
		suite.Require().NoError(err)
		suite.Require().Eventually(func() bool {
			if !c.Connected() {
				return false
			}
			probeCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			return c.Echo(probeCtx) == nil
		}, 20*time.Second, 100*time.Millisecond)
	}

	br = &bridgeType{UUID: bridgeUUID}
	suite.Require().NoError(c.Get(ctx, br))
	suite.Equal("recon-before", br.Name)
	uuid, err := suite.createBridge("recon-after", nil, nil)
	suite.Require().NoError(err)
	suite.Equal(uuid, suite.requireBridgeAdd(added, "recon-after").UUID)
	suite.Require().NoError(c.Get(ctx, &bridgeType{UUID: uuid}))

	notification := c.DisconnectNotify()
	c.Close()
	suite.requireDisconnect(notification)
	suite.Require().False(c.Connected())
	suite.Require().ErrorIs(c.Connect(ctx), client.ErrClosed)
	suite.Require().ErrorIs(c.Echo(ctx), client.ErrNotConnected)

	// A new lifecycle requires a new client. Keep it for TearDownTest so rows
	// created by this test can still be removed after the original is closed.
	options := []client.Option{
		client.WithEndpoint(suite.endpoint),
		client.WithReconnect(2*time.Second, &backoff.ZeroBackOff{}),
	}
	if !suite.inMemory {
		options = append(options, client.WithLeaderOnly(true))
	}
	fresh, err := client.NewOVSDBClient(defDB, options...)
	suite.Require().NoError(err)
	suite.clientWithoutInactvityCheck = fresh
	suite.T().Cleanup(fresh.Close)
	suite.Require().NoError(fresh.Connect(ctx))
	_, err = fresh.Monitor(ctx, fresh.NewMonitor(
		client.WithTable(&ovsType{}),
		client.WithTable(&bridgeType{}),
	))
	suite.Require().NoError(err)
	suite.Require().NoError(fresh.Get(ctx, &bridgeType{UUID: uuid}))
}

func (suite *OVSIntegrationSuite) TestInsertTransactIntegration() {
	bridgeName := "gopher-br7"
	uuid, err := suite.createBridge(bridgeName, nil, nil)
	suite.Require().NoError(err)
	suite.Eventually(func() bool {
		br := &bridgeType{UUID: uuid}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), br)
		return err == nil
	}, 2*time.Second, 500*time.Millisecond)
}

func (suite *OVSIntegrationSuite) TestMultipleOpsTransactIntegration() {
	bridgeName := "a_bridge_to_nowhere"
	uuid, err := suite.createBridge(bridgeName, nil, nil)
	suite.Require().NoError(err)

	// Wait for bridge to appear in cache with the expected initial ExternalIDs.
	// The initial bridge is created with {go: awesome, docker: made-for-each-other}.
	initialExternalIDs := map[string]string{
		"go":     "awesome",
		"docker": "made-for-each-other",
	}
	suite.Eventually(func() bool {
		br := &bridgeType{UUID: uuid}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), br)
		return err == nil && reflect.DeepEqual(br.ExternalIDs, initialExternalIDs)
	}, 2*time.Second, 500*time.Millisecond)

	var operations []ovsdb.Operation
	ovsRow := bridgeType{}
	br := &bridgeType{UUID: uuid}

	op1, err := suite.clientWithoutInactvityCheck.Where(br).
		Mutate(&ovsRow, model.Mutation{
			Field:   &ovsRow.ExternalIDs,
			Mutator: ovsdb.MutateOperationInsert,
			Value:   map[string]string{"one": "1"},
		})
	suite.Require().NoError(err)
	operations = append(operations, op1...)

	op2Mutations := []model.Mutation{
		{
			Field:   &ovsRow.ExternalIDs,
			Mutator: ovsdb.MutateOperationInsert,
			Value:   map[string]string{"two": "2", "three": "3"},
		},
		{
			Field:   &ovsRow.ExternalIDs,
			Mutator: ovsdb.MutateOperationDelete,
			Value:   []string{"docker"},
		},
		{
			Field:   &ovsRow.ExternalIDs,
			Mutator: ovsdb.MutateOperationInsert,
			// Use a value distinct from "made-for-each-other" so the OVS map
			// symmetric-diff unambiguously includes the docker deletion entry.
			Value: map[string]string{"podman": "made-by-podman"},
		},
	}
	op2, err := suite.clientWithoutInactvityCheck.Where(br).Mutate(&ovsRow, op2Mutations...)
	suite.Require().NoError(err)
	operations = append(operations, op2...)

	var op3Comment = "update external ids"
	op3 := ovsdb.Operation{Op: ovsdb.OperationComment, Comment: &op3Comment}
	operations = append(operations, op3)

	reply, err := suite.clientWithoutInactvityCheck.Transact(context.TODO(), operations...)
	suite.Require().NoError(err)

	opErrors, err := ovsdb.CheckOperationResults(reply, operations)
	suite.Require().NoErrorf(err, "errors: %+v, reply: %+v", opErrors, reply)

	expectedExternalIDs := map[string]string{
		"go":     "awesome",
		"podman": "made-by-podman",
		"one":    "1",
		"two":    "2",
		"three":  "3",
	}
	// Reset br on each iteration: model.CloneInto uses json.Unmarshal which
	// merges into existing maps rather than replacing them. A fresh struct
	// ensures deleted keys (e.g. "docker") don't survive across iterations.
	suite.Eventually(func() bool {
		br = &bridgeType{UUID: uuid}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), br)
		return err == nil && reflect.DeepEqual(br.ExternalIDs, expectedExternalIDs)
	}, 2*time.Second, 500*time.Millisecond)
	suite.Exactly(expectedExternalIDs, br.ExternalIDs)
}

func (suite *OVSIntegrationSuite) TestInsertAndDeleteTransactIntegration() {
	bridgeName := "gopher-br5"
	bridgeUUID, err := suite.createBridge(bridgeName, nil, nil)
	suite.Require().NoError(err)

	suite.Eventually(func() bool {
		br := &bridgeType{UUID: bridgeUUID}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), br)
		return err == nil
	}, 2*time.Second, 500*time.Millisecond)

	deleteOp, err := suite.clientWithoutInactvityCheck.Where(&bridgeType{Name: bridgeName}).Delete()
	suite.Require().NoError(err)

	ovsRow := ovsType{}
	delMutateOp, err := suite.clientWithoutInactvityCheck.WhereCache(func(*ovsType) bool { return true }).
		Mutate(&ovsRow, model.Mutation{
			Field:   &ovsRow.Bridges,
			Mutator: ovsdb.MutateOperationDelete,
			Value:   []string{bridgeUUID},
		})

	suite.Require().NoError(err)

	delOperations := append(deleteOp, delMutateOp...)
	delReply, err := suite.clientWithoutInactvityCheck.Transact(context.TODO(), delOperations...)
	suite.Require().NoError(err)

	delOperationErrs, err := ovsdb.CheckOperationResults(delReply, delOperations)
	if err != nil {
		for _, oe := range delOperationErrs {
			suite.T().Error(oe)
		}
		suite.T().Fatal(err)
	}

	suite.Eventually(func() bool {
		br := &bridgeType{UUID: bridgeUUID}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), br)
		return err != nil
	}, 2*time.Second, 500*time.Millisecond)
}

func (suite *OVSIntegrationSuite) TestTableSchemaValidationIntegration() {
	operation := ovsdb.Operation{
		Op:    "insert",
		Table: "InvalidTable",
		Row:   ovsdb.Row(map[string]any{"name": "docker-ovs"}),
	}
	_, err := suite.clientWithoutInactvityCheck.Transact(context.TODO(), operation)
	suite.Require().Error(err)
}

func (suite *OVSIntegrationSuite) TestColumnSchemaInRowValidationIntegration() {
	operation := ovsdb.Operation{
		Op:    "insert",
		Table: "Bridge",
		Row:   ovsdb.Row(map[string]any{"name": "docker-ovs", "invalid_column": "invalid_column"}),
	}

	_, err := suite.clientWithoutInactvityCheck.Transact(context.TODO(), operation)
	suite.Require().Error(err)
}

func (suite *OVSIntegrationSuite) TestColumnSchemaInMultipleRowsValidationIntegration() {
	invalidBridge := ovsdb.Row(map[string]any{"invalid_column": "invalid_column"})
	bridge := ovsdb.Row(map[string]any{"name": "docker-ovs"})
	rows := []ovsdb.Row{invalidBridge, bridge}

	operation := ovsdb.Operation{
		Op:    "insert",
		Table: "Bridge",
		Rows:  rows,
	}
	_, err := suite.clientWithoutInactvityCheck.Transact(context.TODO(), operation)
	suite.Require().Error(err)
}

func (suite *OVSIntegrationSuite) TestColumnSchemaValidationIntegration() {
	operation := ovsdb.Operation{
		Op:      "select",
		Table:   "Bridge",
		Columns: []string{"name", "invalidColumn"},
	}
	_, err := suite.clientWithoutInactvityCheck.Transact(context.TODO(), operation)
	suite.Require().Error(err)
}

func (suite *OVSIntegrationSuite) TestMonitorRPCIntegration() {
	monitor := suite.clientWithInactivityCheck.NewMonitor(client.WithTable(&queueType{}))
	monitor.Method = ovsdb.MonitorRPC
	_, err := suite.clientWithInactivityCheck.Monitor(context.Background(), monitor)
	suite.Require().NoError(err)

	uuid, err := suite.createQueue("monitor_rpc", 7)
	suite.Require().NoError(err)
	suite.Eventually(func() bool {
		return suite.clientWithInactivityCheck.Get(context.Background(), &queueType{UUID: uuid}) == nil
	}, 2*time.Second, 10*time.Millisecond)
}

func (suite *OVSIntegrationSuite) TestMonitorCancelIntegration() {
	monitorID, err := suite.clientWithoutInactvityCheck.Monitor(
		context.TODO(),
		suite.clientWithoutInactvityCheck.NewMonitor(
			client.WithTable(&queueType{}),
		),
	)
	suite.Require().NoError(err)

	uuid1, err := suite.createQueue("test1", 0)
	suite.Require().NoError(err)
	suite.Eventually(func() bool {
		q := &queueType{UUID: uuid1}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), q)
		return err == nil
	}, 2*time.Second, 500*time.Millisecond)

	err = suite.clientWithoutInactvityCheck.MonitorCancel(context.TODO(), monitorID)
	suite.Require().NoError(err)

	uuid2, err := suite.createQueue("test2", 1)
	suite.Require().NoError(err)
	suite.Never(func() bool {
		q := &queueType{UUID: uuid2}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), q)
		return err == nil
	}, 2*time.Second, 500*time.Millisecond)
}

func (suite *OVSIntegrationSuite) TestMonitorConditionIntegration() {
	// Monitor table Queue rows with dscp == 1 or 2.
	queue := queueType{}
	dscp1 := 1
	dscp2 := 2
	conditions := []model.Condition{
		{
			Field:    &queue.DSCP,
			Function: ovsdb.ConditionEqual,
			Value:    &dscp1,
		},
		{
			Field:    &queue.DSCP,
			Function: ovsdb.ConditionEqual,
			Value:    &dscp2,
		},
	}

	monitor := suite.clientWithoutInactvityCheck.NewMonitor(
		client.WithConditionalTable(&queue, conditions),
	)
	monitor.Method = ovsdb.ConditionalMonitorRPC
	_, err := suite.clientWithoutInactvityCheck.Monitor(context.TODO(), monitor)
	suite.Require().NoError(err)

	uuid1, err := suite.createQueue("test1", 1)
	suite.Require().NoError(err)
	suite.Eventually(func() bool {
		q := &queueType{UUID: uuid1}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), q)
		return err == nil
	}, 2*time.Second, 500*time.Millisecond)

	uuid2, err := suite.createQueue("test2", 3)
	suite.Require().NoError(err)
	suite.Never(func() bool {
		q := &queueType{UUID: uuid2}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), q)
		return err == nil
	}, 2*time.Second, 500*time.Millisecond)

	uuid3, err := suite.createQueue("test3", 2)
	suite.Require().NoError(err)
	suite.Eventually(func() bool {
		q := &queueType{UUID: uuid3}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), q)
		return err == nil
	}, 2*time.Second, 500*time.Millisecond)
}

func (suite *OVSIntegrationSuite) TestMonitorConditionInitialSnapshot() {
	name1 := "initial-cond-1"
	name2 := "initial-cond-2"
	uuid1, err := suite.createBridge(name1, nil, nil)
	suite.Require().NoError(err)
	uuid2, err := suite.createBridge(name2, nil, nil)
	suite.Require().NoError(err)

	bridge := bridgeType{}
	_, err = suite.clientWithInactivityCheck.Monitor(
		context.Background(),
		suite.clientWithInactivityCheck.NewMonitor(
			client.WithConditionalTable(&bridge, []model.Condition{
				{Field: &bridge.Name, Function: ovsdb.ConditionEqual, Value: name1},
				{Field: &bridge.Name, Function: ovsdb.ConditionEqual, Value: name2},
			}),
		),
	)
	suite.Require().NoError(err)
	for _, bridgeUUID := range []string{uuid1, uuid2} {
		bridge := &bridgeType{UUID: bridgeUUID}
		suite.Eventually(func() bool {
			return suite.clientWithInactivityCheck.Get(context.Background(), bridge) == nil
		}, 2*time.Second, 10*time.Millisecond)
	}
}

func (suite *OVSIntegrationSuite) TestMonitorConditionDefaultValue() {
	uuid, err := suite.createBridge("default-condition", nil, nil)
	suite.Require().NoError(err)
	bridge := &bridgeType{UUID: uuid}
	suite.Eventually(func() bool {
		return suite.clientWithoutInactvityCheck.Get(context.Background(), bridge) == nil
	}, 2*time.Second, 10*time.Millisecond)

	bridge.DatapathType = "system"
	ops, err := suite.clientWithoutInactvityCheck.Where(bridge).Update(bridge, &bridge.DatapathType)
	suite.Require().NoError(err)
	results, err := suite.clientWithoutInactvityCheck.Transact(context.Background(), ops...)
	suite.Require().NoError(err)
	_, err = ovsdb.CheckOperationResults(results, ops)
	suite.Require().NoError(err)

	conditionModel := bridgeType{}
	_, err = suite.clientWithInactivityCheck.Monitor(
		context.Background(),
		suite.clientWithInactivityCheck.NewMonitor(
			client.WithConditionalTable(&conditionModel, []model.Condition{{
				Field: &conditionModel.DatapathType, Function: ovsdb.ConditionEqual, Value: "",
			}}),
		),
	)
	suite.Require().NoError(err)
	suite.Require().Error(suite.clientWithInactivityCheck.Get(context.Background(), &bridgeType{UUID: uuid}))

	bridge.DatapathType = ""
	ops, err = suite.clientWithoutInactvityCheck.Where(bridge).Update(bridge, &bridge.DatapathType)
	suite.Require().NoError(err)
	results, err = suite.clientWithoutInactvityCheck.Transact(context.Background(), ops...)
	suite.Require().NoError(err)
	_, err = ovsdb.CheckOperationResults(results, ops)
	suite.Require().NoError(err)
	suite.Eventually(func() bool {
		return suite.clientWithInactivityCheck.Get(context.Background(), &bridgeType{UUID: uuid}) == nil
	}, 2*time.Second, 10*time.Millisecond)
}

func (suite *OVSIntegrationSuite) TestMonitorConditionMapIncludes() {
	bridge := bridgeType{}
	_, err := suite.clientWithInactivityCheck.Monitor(
		context.Background(),
		suite.clientWithInactivityCheck.NewMonitor(
			client.WithConditionalTable(&bridge, []model.Condition{{
				Field:    &bridge.ExternalIDs,
				Function: ovsdb.ConditionIncludes,
				Value:    map[string]string{"owner": "monitor-test"},
			}}),
		),
	)
	suite.Require().NoError(err)

	uuid, err := suite.createBridge("map-condition", map[string]string{"owner": "monitor-test", "kind": "integration"}, nil)
	suite.Require().NoError(err)
	suite.Eventually(func() bool {
		return suite.clientWithInactivityCheck.Get(context.Background(), &bridgeType{UUID: uuid}) == nil
	}, 2*time.Second, 10*time.Millisecond)
}

func (suite *OVSIntegrationSuite) TestSelectExplicitColumns() {
	name := "select-columns"
	uuid, err := suite.createBridge(name, nil, nil)
	suite.Require().NoError(err)
	op := ovsdb.Operation{
		Op:      ovsdb.OperationSelect,
		Table:   "Bridge",
		Columns: []string{"name"},
		Where: []ovsdb.Condition{
			ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, ovsdb.UUID{GoUUID: uuid}),
		},
	}
	results, err := suite.clientWithoutInactvityCheck.Transact(context.Background(), op)
	suite.Require().NoError(err)
	opErrors, err := ovsdb.CheckOperationResults(results, []ovsdb.Operation{op})
	suite.Require().NoErrorf(err, "%+v", opErrors)
	suite.Require().Len(results, 1)
	suite.Require().Len(results[0].Rows, 1)
	suite.Equal(ovsdb.Row{"name": name}, results[0].Rows[0])

	_, err = suite.createBridge("select-columns-duplicate", nil, nil)
	suite.Require().NoError(err)
	op = ovsdb.Operation{
		Op:      ovsdb.OperationSelect,
		Table:   "Bridge",
		Columns: []string{"datapath_type"},
		Where:   []ovsdb.Condition{},
	}
	results, err = suite.clientWithoutInactvityCheck.Transact(context.Background(), op)
	suite.Require().NoError(err)
	opErrors, err = ovsdb.CheckOperationResults(results, []ovsdb.Operation{op})
	suite.Require().NoErrorf(err, "%+v", opErrors)
	suite.Require().Len(results, 1)
	suite.Require().Len(results[0].Rows, 1)
	suite.Equal(ovsdb.Row{"datapath_type": ""}, results[0].Rows[0])
}

func (suite *OVSIntegrationSuite) TestInsertDuplicateTransactIntegration() {
	uuid, err := suite.createBridge("br-dup", nil, nil)
	suite.Require().NoError(err)

	suite.Eventually(func() bool {
		br := &bridgeType{UUID: uuid}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), br)
		return err == nil
	}, 2*time.Second, 500*time.Millisecond)

	_, err = suite.createBridge("br-dup", nil, nil)
	suite.Require().Error(err)
	var constraintViolation *ovsdb.ConstraintViolation
	suite.ErrorAs(err, &constraintViolation)
}

func (suite *OVSIntegrationSuite) TestUpdate() {
	uuid, err := suite.createBridge("br-update", nil, nil)
	suite.Require().NoError(err)

	suite.Eventually(func() bool {
		br := &bridgeType{UUID: uuid}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), br)
		return err == nil
	}, 2*time.Second, 500*time.Millisecond)

	bridgeRow := &bridgeType{UUID: uuid}
	err = suite.clientWithoutInactvityCheck.Get(context.Background(), bridgeRow)
	suite.Require().NoError(err)

	// try to modify immutable field
	bridgeRow.Name = "br-update2"
	_, err = suite.clientWithoutInactvityCheck.Where(bridgeRow).Update(bridgeRow, &bridgeRow.Name)
	suite.Require().Error(err)
	bridgeRow.Name = "br-update"
	// update many fields
	bridgeRow.ExternalIDs["baz"] = "foobar"
	bridgeRow.OtherConfig = map[string]string{"foo": "bar"}
	ops, err := suite.clientWithoutInactvityCheck.Where(bridgeRow).Update(bridgeRow)
	suite.Require().NoError(err)
	reply, err := suite.clientWithoutInactvityCheck.Transact(context.Background(), ops...)
	suite.Require().NoError(err)
	opErrs, err := ovsdb.CheckOperationResults(reply, ops)
	suite.Require().NoErrorf(err, "%+v", opErrs)

	suite.Eventually(func() bool {
		br := &bridgeType{UUID: uuid}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), br)
		if err != nil {
			return false
		}
		return reflect.DeepEqual(br, bridgeRow)
	}, 2*time.Second, 50*time.Millisecond)

	newExternalIDs := map[string]string{"foo": "bar"}
	bridgeRow.ExternalIDs = newExternalIDs
	ops, err = suite.clientWithoutInactvityCheck.Where(bridgeRow).Update(bridgeRow, &bridgeRow.ExternalIDs)
	suite.Require().NoError(err)
	reply, err = suite.clientWithoutInactvityCheck.Transact(context.Background(), ops...)
	suite.Require().NoError(err)
	opErr, err := ovsdb.CheckOperationResults(reply, ops)
	suite.Require().NoErrorf(err, "Populate2: %+v", opErr)

	suite.Eventually(func() bool {
		br := &bridgeType{UUID: uuid}
		err := suite.clientWithoutInactvityCheck.Get(context.Background(), br)
		if err != nil {
			return false
		}
		return reflect.DeepEqual(br, bridgeRow)
	}, 2*time.Second, 500*time.Millisecond)
}

// createBridge creates a bridge with the given name and optional configuration.
// If externalIDs is nil, default IDs are used.
// If failMode is nil, BridgeFailModeSecure is used.
func (suite *OVSIntegrationSuite) createBridge(bridgeName string, externalIDs map[string]string, failMode *BridgeFailMode) (string, error) {
	// Set defaults if options are nil
	if externalIDs == nil {
		externalIDs = map[string]string{
			"go":     "awesome",
			"docker": "made-for-each-other",
		}
	}
	if failMode == nil {
		secureMode := BridgeFailModeSecure
		failMode = &secureMode
	}

	// NamedUUID is used to add multiple related Operations in a single Transact operation
	namedUUID := "gopher" // Revert to fixed named UUID as each create is a separate transaction
	br := bridgeType{
		UUID:        namedUUID,
		Name:        bridgeName,
		ExternalIDs: externalIDs,
		FailMode:    failMode,
	}

	insertOp, err := suite.clientWithoutInactvityCheck.Create(&br)
	suite.Require().NoError(err)

	// Inserting a Bridge row in Bridge table requires mutating the open_vswitch table.
	ovsRow := ovsType{}
	mutateOp, err := suite.clientWithoutInactvityCheck.WhereCache(func(*ovsType) bool { return true }).
		Mutate(&ovsRow, model.Mutation{
			Field:   &ovsRow.Bridges,
			Mutator: ovsdb.MutateOperationInsert,
			Value:   []string{namedUUID},
		})
	suite.Require().NoError(err)

	operations := append(insertOp, mutateOp...)
	reply, err := suite.clientWithoutInactvityCheck.Transact(context.TODO(), operations...)
	suite.Require().NoError(err)

	_, err = ovsdb.CheckOperationResults(reply, operations)
	if err != nil {
		return "", err // Return operation result error
	}
	// Ensure we return the *actual* UUID from the reply, not the named one
	if len(reply) > 0 {
		return reply[0].UUID.GoUUID, nil
	}
	return "", fmt.Errorf("no UUID returned in transaction reply")
}

func (suite *OVSIntegrationSuite) TestCreateIPFIX() {
	// Create a IPFIX row and update the bridge in the same transaction
	uuid, err := suite.createBridge("br-ipfix", nil, nil)
	suite.Require().NoError(err)
	namedUUID := "gopher"
	ipfix := ipfixType{
		UUID:    namedUUID,
		Targets: []string{"127.0.0.1:6650"},
	}
	insertOp, err := suite.clientWithoutInactvityCheck.Create(&ipfix)
	suite.Require().NoError(err)

	bridge := bridgeType{
		UUID:  uuid,
		IPFIX: &namedUUID,
	}
	updateOps, err := suite.clientWithoutInactvityCheck.Where(&bridge).Update(&bridge, &bridge.IPFIX)
	suite.Require().NoError(err)
	operations := append(insertOp, updateOps...)
	reply, err := suite.clientWithoutInactvityCheck.Transact(context.TODO(), operations...)
	suite.Require().NoError(err)
	opErrs, err := ovsdb.CheckOperationResults(reply, operations)
	if err != nil {
		for _, oe := range opErrs {
			suite.T().Error(oe)
		}
	}

	// Delete the IPFIX row by removing it's strong reference
	bridge.IPFIX = nil
	updateOps, err = suite.clientWithoutInactvityCheck.Where(&bridge).Update(&bridge, &bridge.IPFIX)
	suite.Require().NoError(err)
	reply, err = suite.clientWithoutInactvityCheck.Transact(context.TODO(), updateOps...)
	suite.Require().NoError(err)
	opErrs, err = ovsdb.CheckOperationResults(reply, updateOps)
	if err != nil {
		for _, oe := range opErrs {
			suite.T().Error(oe)
		}
	}
	suite.Require().NoError(err)

	//Assert the IPFIX table is empty
	ipfixes := []ipfixType{}
	err = suite.clientWithoutInactvityCheck.List(context.Background(), &ipfixes)
	suite.Require().NoError(err)
	suite.Empty(ipfixes)

}

func (suite *OVSIntegrationSuite) TestWait() {
	var err error
	brName := "br-wait-for-it"

	// Use Wait to ensure bridge does not exist yet
	bridgeRow := &bridgeType{
		Name: brName,
	}
	conditions := []model.Condition{
		{
			Field:    &bridgeRow.Name,
			Function: ovsdb.ConditionEqual,
			Value:    brName,
		},
	}
	timeout := 0
	ops, err := suite.clientWithoutInactvityCheck.WhereAny(bridgeRow, conditions...).Wait(
		ovsdb.WaitConditionNotEqual, &timeout, bridgeRow, &bridgeRow.Name)
	suite.Require().NoError(err)
	reply, err := suite.clientWithoutInactvityCheck.Transact(context.Background(), ops...)
	suite.Require().NoError(err)
	opErrs, err := ovsdb.CheckOperationResults(reply, ops)
	suite.Require().NoErrorf(err, "%+v", opErrs)

	// Now, create the bridge
	_, err = suite.createBridge(brName, nil, nil)
	suite.Require().NoError(err)

	// Use wait to verify bridge's existence
	bridgeRow = &bridgeType{
		Name:     brName,
		FailMode: &BridgeFailModeSecure,
	}
	conditions = []model.Condition{
		{
			Field:    &bridgeRow.FailMode,
			Function: ovsdb.ConditionEqual,
			Value:    &BridgeFailModeSecure,
		},
	}
	timeout = 2 * 1000 // 2 seconds (in milliseconds)
	ops, err = suite.clientWithoutInactvityCheck.WhereAny(bridgeRow, conditions...).Wait(
		ovsdb.WaitConditionEqual, &timeout, bridgeRow, &bridgeRow.FailMode)
	suite.Require().NoError(err)
	reply, err = suite.clientWithoutInactvityCheck.Transact(context.Background(), ops...)
	suite.Require().NoError(err)
	opErrs, err = ovsdb.CheckOperationResults(reply, ops)
	suite.Require().NoErrorf(err, "%+v", opErrs)

	// Use wait to get a txn error due to until condition that is not happening
	timeout = 222 // milliseconds
	ops, err = suite.clientWithoutInactvityCheck.WhereAny(bridgeRow, conditions...).Wait(
		ovsdb.WaitConditionNotEqual, &timeout, bridgeRow, &bridgeRow.FailMode)
	suite.Require().NoError(err)
	reply, err = suite.clientWithoutInactvityCheck.Transact(context.Background(), ops...)
	suite.Require().NoError(err)
	_, err = ovsdb.CheckOperationResults(reply, ops)
	suite.Require().Error(err)
}

func (suite *OVSIntegrationSuite) createQueue(uuid string, dscp int) (string, error) {
	q := queueType{
		UUID: uuid,
		DSCP: &dscp,
	}

	insertOp, err := suite.clientWithoutInactvityCheck.Create(&q)
	suite.Require().NoError(err)
	reply, err := suite.clientWithoutInactvityCheck.Transact(context.TODO(), insertOp...)
	suite.Require().NoError(err)

	_, err = ovsdb.CheckOperationResults(reply, insertOp)
	return reply[0].UUID.GoUUID, err
}

func (suite *OVSIntegrationSuite) TestOpsWaitForReconnect() {
	namedUUID := "trozet"
	ipfix := ipfixType{
		UUID:    namedUUID,
		Targets: []string{"127.0.0.1:6650"},
	}

	// Shutdown client
	suite.clientWithoutInactvityCheck.Disconnect()

	var err error
	// Connected becomes false before the asynchronous disconnect handler has
	// cleared the RPC client. Wait until teardown is complete before changing
	// the reconnect option.
	suite.Eventually(func() bool {
		err = suite.clientWithoutInactvityCheck.SetOption(
			client.WithReconnect(2*time.Second, &backoff.ZeroBackOff{}),
		)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	suite.Require().NoError(err)
	var insertOp []ovsdb.Operation
	insertOp, err = suite.clientWithoutInactvityCheck.Create(&ipfix)
	suite.Require().NoError(err)

	errCh := make(chan error, 1)
	wg := sync.WaitGroup{}
	wg.Add(1)
	// delay reconnecting for 5 seconds
	go func() {
		time.Sleep(5 * time.Second)
		err := suite.clientWithoutInactvityCheck.Connect(context.Background())
		errCh <- err
		wg.Done()
	}()

	// execute the transaction, should not fail and execute after reconnection
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reply, err := suite.clientWithoutInactvityCheck.Transact(ctx, insertOp...)
	suite.Require().NoError(err)

	_, err = ovsdb.CheckOperationResults(reply, insertOp)
	suite.Require().NoError(err)

	wg.Wait()
	err = <-errCh
	suite.Require().NoError(err)

}

func (suite *OVSIntegrationSuite) TestUnsetOptional() {
	// Create the default bridge which has an optional FailMode set
	uuid, err := suite.createBridge("br-with-optional-unset", nil, nil)
	suite.Require().NoError(err)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Second)
	defer cancel()

	br := bridgeType{
		UUID: uuid,
	}

	// verify the bridge has FailMode set
	suite.Eventually(func() bool {
		err = suite.clientWithoutInactvityCheck.Get(ctx, &br)
		return err == nil
	}, 2*time.Second, 50*time.Millisecond)
	suite.Require().NoError(err)
	suite.NotNil(br.FailMode)

	// modify bridge to unset BridgeFailMode
	br.FailMode = nil
	ops, err := suite.clientWithoutInactvityCheck.Where(&br).Update(&br, &br.FailMode)
	suite.Require().NoError(err)
	r, err := suite.clientWithoutInactvityCheck.Transact(ctx, ops...)
	suite.Require().NoError(err)
	_, err = ovsdb.CheckOperationResults(r, ops)
	suite.Require().NoError(err)

	// verify the bridge has FailMode unset
	suite.Eventually(func() bool {
		err = suite.clientWithoutInactvityCheck.Get(ctx, &br)
		return err == nil && br.FailMode == nil
	}, 2*time.Second, 50*time.Millisecond)
	suite.Nil(br.FailMode)
}

func (suite *OVSIntegrationSuite) TestUpdateOptional() {
	// Create the default bridge which has an optional FailMode set
	uuid, err := suite.createBridge("br-with-optional-update", nil, nil)
	suite.Require().NoError(err)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Second)
	defer cancel()

	br := bridgeType{
		UUID: uuid,
	}

	// verify the bridge has FailMode set
	suite.Eventually(func() bool {
		err = suite.clientWithoutInactvityCheck.Get(ctx, &br)
		return err == nil
	}, 2*time.Second, 50*time.Millisecond)
	suite.Require().NoError(err)
	suite.Equal(&BridgeFailModeSecure, br.FailMode)

	// modify bridge to update BridgeFailMode
	br.FailMode = &BridgeFailModeStandalone
	ops, err := suite.clientWithoutInactvityCheck.Where(&br).Update(&br, &br.FailMode)
	suite.Require().NoError(err)
	r, err := suite.clientWithoutInactvityCheck.Transact(ctx, ops...)
	suite.Require().NoError(err)
	_, err = ovsdb.CheckOperationResults(r, ops)
	suite.Require().NoError(err)

	// verify the bridge has FailMode updated
	suite.Eventually(func() bool {
		err = suite.clientWithoutInactvityCheck.Get(ctx, &br)
		return err == nil && br.FailMode != nil && *br.FailMode == BridgeFailModeStandalone
	}, 2*time.Second, 50*time.Millisecond)
	suite.Equal(&BridgeFailModeStandalone, br.FailMode)
}

func (suite *OVSIntegrationSuite) TestMultipleOpsSameRow() {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Second)
	defer cancel()

	var ops []ovsdb.Operation
	var op []ovsdb.Operation

	// Use raw ops for the tables we don't have in the model, they are not the
	// target of the test and are just used to comply with the schema
	// referential integrity
	iface1UUID := "iface1"
	op = []ovsdb.Operation{
		{
			Op:       ovsdb.OperationInsert,
			Table:    "Interface",
			UUIDName: iface1UUID,
			Row: ovsdb.Row{
				"name": iface1UUID,
			},
		},
	}
	ops = append(ops, op...)
	port1InsertOp := len(ops)
	port1UUID := "port1"
	op = []ovsdb.Operation{
		{
			Op:       ovsdb.OperationInsert,
			Table:    "Port",
			UUIDName: port1UUID,
			Row: ovsdb.Row{
				"name":       port1UUID,
				"interfaces": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: iface1UUID}}},
			},
		},
	}
	ops = append(ops, op...)

	iface10UUID := "iface10"
	op = []ovsdb.Operation{
		{
			Op:       ovsdb.OperationInsert,
			Table:    "Interface",
			UUIDName: iface10UUID,
			Row: ovsdb.Row{
				"name": iface10UUID,
			},
		},
	}
	ops = append(ops, op...)
	port10InsertOp := len(ops)
	port10UUID := "port10"
	op = []ovsdb.Operation{
		{
			Op:       ovsdb.OperationInsert,
			Table:    "Port",
			UUIDName: port10UUID,
			Row: ovsdb.Row{
				"name":       port10UUID,
				"interfaces": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: iface10UUID}}},
			},
		},
	}
	ops = append(ops, op...)

	// Insert a bridge and register it in the OVS table
	bridgeInsertOp := len(ops)
	bridgeUUID := "bridge_multiple_ops_same_row"
	datapathID := "datapathID"
	br := bridgeType{
		UUID:        bridgeUUID,
		Name:        bridgeUUID,
		DatapathID:  &datapathID,
		Ports:       []string{port10UUID, port1UUID},
		ExternalIDs: map[string]string{"key1": "value1"},
	}
	op, err := suite.clientWithoutInactvityCheck.Create(&br)
	suite.Require().NoError(err)
	ops = append(ops, op...)

	ovs := ovsType{}
	op, err = suite.clientWithoutInactvityCheck.WhereCache(func(*ovsType) bool { return true }).Mutate(&ovs, model.Mutation{
		Field:   &ovs.Bridges,
		Mutator: ovsdb.MutateOperationInsert,
		Value:   []string{bridgeUUID},
	})
	suite.Require().NoError(err)
	ops = append(ops, op...)

	results, err := suite.clientWithoutInactvityCheck.Transact(ctx, ops...)
	suite.Require().NoError(err)

	_, err = ovsdb.CheckOperationResults(results, ops)
	suite.Require().NoError(err)

	// find out the real UUIDs
	port1UUID = results[port1InsertOp].UUID.GoUUID
	port10UUID = results[port10InsertOp].UUID.GoUUID
	bridgeUUID = results[bridgeInsertOp].UUID.GoUUID

	ops = []ovsdb.Operation{}

	// Do several ops with the bridge in the same transaction
	br.Ports = []string{port10UUID}
	br.ExternalIDs = map[string]string{"key1": "value1", "key10": "value10"}
	op, err = suite.clientWithoutInactvityCheck.Where(&br).Update(&br, &br.Ports, &br.ExternalIDs)
	suite.Require().NoError(err)
	ops = append(ops, op...)

	op, err = suite.clientWithoutInactvityCheck.Where(&br).Mutate(&br,
		model.Mutation{
			Field:   &br.ExternalIDs,
			Mutator: ovsdb.MutateOperationInsert,
			Value:   map[string]string{"keyA": "valueA"},
		},
		model.Mutation{
			Field:   &br.Ports,
			Mutator: ovsdb.MutateOperationInsert,
			Value:   []string{port1UUID},
		},
	)
	suite.Require().NoError(err)
	ops = append(ops, op...)

	op, err = suite.clientWithoutInactvityCheck.Where(&br).Mutate(&br,
		model.Mutation{
			Field:   &br.ExternalIDs,
			Mutator: ovsdb.MutateOperationDelete,
			Value:   map[string]string{"key10": "value10"},
		},
		model.Mutation{
			Field:   &br.Ports,
			Mutator: ovsdb.MutateOperationDelete,
			Value:   []string{port10UUID},
		},
	)
	suite.Require().NoError(err)
	ops = append(ops, op...)

	datapathID = "datapathID_updated"
	op, err = suite.clientWithoutInactvityCheck.Where(&br).Update(&br, &br.DatapathID)
	suite.Require().NoError(err)
	ops = append(ops, op...)

	br.DatapathID = nil
	op, err = suite.clientWithoutInactvityCheck.Where(&br).Update(&br, &br.DatapathID)
	suite.Require().NoError(err)
	ops = append(ops, op...)

	results, err = suite.clientWithoutInactvityCheck.Transact(ctx, ops...)
	suite.Require().NoError(err)

	errors, err := ovsdb.CheckOperationResults(results, ops)
	suite.Require().NoError(err)
	suite.Nil(errors)
	suite.Len(results, len(ops))

	expectedPorts := []string{port1UUID}
	expectedExternalIDs := map[string]string{"key1": "value1", "keyA": "valueA"}
	br = bridgeType{
		UUID: bridgeUUID,
	}
	suite.Eventually(func() bool {
		br = bridgeType{UUID: bridgeUUID}
		err = suite.clientWithoutInactvityCheck.Get(ctx, &br)
		return err == nil &&
			reflect.DeepEqual(br.Ports, expectedPorts) &&
			reflect.DeepEqual(br.ExternalIDs, expectedExternalIDs) &&
			br.DatapathID == nil
	}, 5*time.Second, 50*time.Millisecond)
	suite.Equal(expectedPorts, br.Ports)
	suite.Equal(expectedExternalIDs, br.ExternalIDs)
	suite.Nil(br.DatapathID)
}

func (suite *OVSIntegrationSuite) TestReferentialIntegrity() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// fetch the OVS UUID
	var ovs []*ovsType
	err := suite.clientWithoutInactvityCheck.WhereCache(func(*ovsType) bool { return true }).List(ctx, &ovs)
	suite.Require().NoError(err)
	suite.Len(ovs, 1)

	// UUIDs to use throughout the tests
	ovsUUID := ovs[0].UUID
	bridgeUUID := uuid.New().String()
	port1UUID := uuid.New().String()
	port2UUID := uuid.New().String()
	interfaceUUID := uuid.New().String()
	mirrorUUID := uuid.New().String()

	// monitor additional table specific to this test
	_, err = suite.clientWithoutInactvityCheck.Monitor(ctx,
		suite.clientWithoutInactvityCheck.NewMonitor(
			client.WithTable(&portType{}),
			client.WithTable(&interfaceType{}),
			client.WithTable(&mirrorType{}),
		),
	)
	suite.Require().NoError(err)

	// the test adds an additional op to initialOps to set a reference to
	// the bridge in OVS table
	// the test deletes expectModels at the end
	tests := []struct {
		name             string
		initialOps       []ovsdb.Operation
		testOps          func(client.Client) ([]ovsdb.Operation, error)
		expectModels     []model.Model
		dontExpectModels []model.Model
		expectErr        bool
	}{
		{
			name: "strong reference is garbage collected",
			initialOps: []ovsdb.Operation{
				{
					Op:    ovsdb.OperationInsert,
					Table: "Bridge",
					UUID:  bridgeUUID,
					Row: ovsdb.Row{
						"name":    bridgeUUID,
						"ports":   ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: port1UUID}}},
						"mirrors": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: mirrorUUID}}},
					},
				},
				{
					Op:    ovsdb.OperationInsert,
					Table: "Port",
					UUID:  port1UUID,
					Row: ovsdb.Row{
						"name":       port1UUID,
						"interfaces": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: interfaceUUID}}},
					},
				},
				{
					Op:    ovsdb.OperationInsert,
					Table: "Interface",
					UUID:  interfaceUUID,
					Row: ovsdb.Row{
						"name": interfaceUUID,
					},
				},
				{
					Op:    ovsdb.OperationInsert,
					Table: "Mirror",
					UUID:  mirrorUUID,
					Row: ovsdb.Row{
						"name":            mirrorUUID,
						"select_src_port": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: port1UUID}}},
					},
				},
			},
			testOps: func(c client.Client) ([]ovsdb.Operation, error) {
				// remove the mirror reference
				b := &bridgeType{UUID: bridgeUUID}
				return c.Where(b).Update(b, &b.Mirrors)
			},
			expectModels: []model.Model{
				&bridgeType{UUID: bridgeUUID, Name: bridgeUUID, Ports: []string{port1UUID}},
				&portType{UUID: port1UUID, Name: port1UUID, Interfaces: []string{interfaceUUID}},
				&interfaceType{UUID: interfaceUUID, Name: interfaceUUID},
			},
			dontExpectModels: []model.Model{
				// mirror should have been garbage collected
				&mirrorType{UUID: mirrorUUID},
			},
		},
		{
			name: "adding non-root row that is not strongly reference is a noop",
			initialOps: []ovsdb.Operation{
				{
					Op:    ovsdb.OperationInsert,
					Table: "Bridge",
					UUID:  bridgeUUID,
					Row: ovsdb.Row{
						"name": bridgeUUID,
					},
				},
			},
			testOps: func(c client.Client) ([]ovsdb.Operation, error) {
				// add a mirror
				m := &mirrorType{UUID: mirrorUUID, Name: mirrorUUID}
				return c.Create(m)
			},
			expectModels: []model.Model{
				&bridgeType{UUID: bridgeUUID, Name: bridgeUUID},
			},
			dontExpectModels: []model.Model{
				// mirror should have not been added as is not referenced from anywhere
				&mirrorType{UUID: mirrorUUID},
			},
		},
		{
			name: "adding non-existent strong reference fails",
			initialOps: []ovsdb.Operation{
				{
					Op:    ovsdb.OperationInsert,
					Table: "Bridge",
					UUID:  bridgeUUID,
					Row: ovsdb.Row{
						"name": bridgeUUID,
					},
				},
			},
			testOps: func(c client.Client) ([]ovsdb.Operation, error) {
				// add a mirror
				b := &bridgeType{UUID: bridgeUUID, Mirrors: []string{mirrorUUID}}
				return c.Where(b).Update(b, &b.Mirrors)
			},
			expectModels: []model.Model{
				&bridgeType{UUID: bridgeUUID, Name: bridgeUUID},
			},
			expectErr: true,
		},
		{
			name: "weak reference is garbage collected",
			initialOps: []ovsdb.Operation{
				{
					Op:    ovsdb.OperationInsert,
					Table: "Bridge",
					UUID:  bridgeUUID,
					Row: ovsdb.Row{
						"name":    bridgeUUID,
						"ports":   ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: port1UUID}, ovsdb.UUID{GoUUID: port2UUID}}},
						"mirrors": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: mirrorUUID}}},
					},
				},
				{
					Op:    ovsdb.OperationInsert,
					Table: "Port",
					UUID:  port1UUID,
					Row: ovsdb.Row{
						"name":       port1UUID,
						"interfaces": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: interfaceUUID}}},
					},
				},
				{
					Op:    ovsdb.OperationInsert,
					Table: "Port",
					UUID:  port2UUID,
					Row: ovsdb.Row{
						"name":       port2UUID,
						"interfaces": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: interfaceUUID}}},
					},
				},
				{
					Op:    ovsdb.OperationInsert,
					Table: "Interface",
					UUID:  interfaceUUID,
					Row: ovsdb.Row{
						"name": interfaceUUID,
					},
				},
				{
					Op:    ovsdb.OperationInsert,
					Table: "Mirror",
					UUID:  mirrorUUID,
					Row: ovsdb.Row{
						"name":            mirrorUUID,
						"select_src_port": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: port1UUID}, ovsdb.UUID{GoUUID: port2UUID}}},
					},
				},
			},
			testOps: func(c client.Client) ([]ovsdb.Operation, error) {
				// remove port1
				b := &bridgeType{UUID: bridgeUUID, Ports: []string{port2UUID}}
				return c.Where(b).Update(b, &b.Ports)
			},
			expectModels: []model.Model{
				&bridgeType{UUID: bridgeUUID, Name: bridgeUUID, Ports: []string{port2UUID}, Mirrors: []string{mirrorUUID}},
				&portType{UUID: port2UUID, Name: port2UUID, Interfaces: []string{interfaceUUID}},
				// mirror reference to port1 should have been garbage collected
				&mirrorType{UUID: mirrorUUID, Name: mirrorUUID, SelectSrcPort: []string{port2UUID}},
			},
			dontExpectModels: []model.Model{
				&portType{UUID: port1UUID},
			},
		},
		{
			name: "adding a weak reference to a non-existent row is a noop",
			initialOps: []ovsdb.Operation{
				{
					Op:    ovsdb.OperationInsert,
					Table: "Bridge",
					UUID:  bridgeUUID,
					Row: ovsdb.Row{
						"name":    bridgeUUID,
						"ports":   ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: port1UUID}}},
						"mirrors": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: mirrorUUID}}},
					},
				},
				{
					Op:    ovsdb.OperationInsert,
					Table: "Port",
					UUID:  port1UUID,
					Row: ovsdb.Row{
						"name":       port1UUID,
						"interfaces": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: interfaceUUID}}},
					},
				},
				{
					Op:    ovsdb.OperationInsert,
					Table: "Interface",
					UUID:  interfaceUUID,
					Row: ovsdb.Row{
						"name": interfaceUUID,
					},
				},
				{
					Op:    ovsdb.OperationInsert,
					Table: "Mirror",
					UUID:  mirrorUUID,
					Row: ovsdb.Row{
						"name":            mirrorUUID,
						"select_src_port": ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: port1UUID}}},
					},
				},
			},
			testOps: func(c client.Client) ([]ovsdb.Operation, error) {
				// add reference to non-existent port2
				m := &mirrorType{UUID: mirrorUUID, SelectSrcPort: []string{port1UUID, port2UUID}}
				return c.Where(m).Update(m, &m.SelectSrcPort)
			},
			expectModels: []model.Model{
				&bridgeType{UUID: bridgeUUID, Name: bridgeUUID, Ports: []string{port1UUID}, Mirrors: []string{mirrorUUID}},
				&portType{UUID: port1UUID, Name: port1UUID, Interfaces: []string{interfaceUUID}},
				&interfaceType{UUID: interfaceUUID, Name: interfaceUUID},
				// mirror reference to port2 should have been garbage collected resulting in noop
				&mirrorType{UUID: mirrorUUID, Name: mirrorUUID, SelectSrcPort: []string{port1UUID}},
			},
		},
	}

	for _, tt := range tests {
		suite.Run(tt.name, func() {
			c := suite.clientWithoutInactvityCheck

			// add the bridge reference to the initial ops
			ops := append(tt.initialOps, ovsdb.Operation{
				Op:    ovsdb.OperationMutate,
				Table: "Open_vSwitch",
				Mutations: []ovsdb.Mutation{
					{
						Mutator: ovsdb.MutateOperationInsert,
						Column:  "bridges",
						Value:   ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: bridgeUUID}}},
					},
				},
				Where: []ovsdb.Condition{
					{
						Column:   "_uuid",
						Function: ovsdb.ConditionEqual,
						Value:    ovsdb.UUID{GoUUID: ovsUUID},
					},
				},
			})

			results, err := c.Transact(ctx, ops...)
			suite.Require().NoError(err)
			suite.Len(results, len(ops))

			errors, err := ovsdb.CheckOperationResults(results, ops)
			suite.Nil(errors)
			suite.Require().NoError(err)

			ops, err = tt.testOps(c)
			suite.Require().NoError(err)

			results, err = c.Transact(ctx, ops...)
			suite.Require().NoError(err)

			errors, err = ovsdb.CheckOperationResults(results, ops)
			suite.Nil(errors)
			if tt.expectErr {
				suite.Require().Error(err)
			} else {
				suite.Require().NoError(err)
			}

			suite.Eventually(func() bool {
				for _, m := range tt.expectModels {
					actual := model.Clone(m)
					if err := c.Get(ctx, actual); err != nil {
						return false
					}
					if !reflect.DeepEqual(m, actual) {
						return false
					}
				}
				for _, m := range tt.dontExpectModels {
					if err := c.Get(ctx, m); err == nil {
						return false
					}
				}
				return true
			}, 2*time.Second, 50*time.Millisecond)
			for _, m := range tt.expectModels {
				actual := model.Clone(m)
				err := c.Get(ctx, actual)
				suite.Require().NoError(err, "when expecting model %v", m)
				suite.Equal(m, actual)
			}

			for _, m := range tt.dontExpectModels {
				err := c.Get(ctx, m)
				suite.Require().ErrorIs(err, client.ErrNotFound, "when expecting model %v", m)
			}

			ops = []ovsdb.Operation{}
			for _, m := range tt.expectModels {
				op, err := c.Where(m).Delete()
				suite.Require().NoError(err)
				suite.Len(op, 1)
				ops = append(ops, op...)
			}

			// remove the bridge reference
			ops = append(ops, ovsdb.Operation{
				Op:    ovsdb.OperationMutate,
				Table: "Open_vSwitch",
				Mutations: []ovsdb.Mutation{
					{
						Mutator: ovsdb.MutateOperationDelete,
						Column:  "bridges",
						Value:   ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: bridgeUUID}}},
					},
				},
				Where: []ovsdb.Condition{
					{
						Column:   "_uuid",
						Function: ovsdb.ConditionEqual,
						Value:    ovsdb.UUID{GoUUID: ovsUUID},
					},
				},
			})

			results, err = c.Transact(context.Background(), ops...)
			suite.Require().NoError(err)
			suite.Len(results, len(ops))

			errors, err = ovsdb.CheckOperationResults(results, ops)
			suite.Nil(errors)
			suite.Require().NoError(err)
		})
	}
}

func (suite *OVSIntegrationSuite) TestSelectIntegrity() {
	// Create some data
	bridgeName1 := "br-sel1"
	bridgeName2 := "br-sel2"
	bridgeName3 := "br-sel3" // Unique name, shared external ID with bridge 1

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // Increased timeout slightly more
	defer cancel()

	// ===== Initial State Check =====
	var initialBridges []*bridgeType
	bridgeModelInstance := bridgeType{} // Model instance for context resolution

	// Use the client *without* monitors for Select tests
	selectClient := suite.clientWithInactivityCheck

	// 1. Generate Select operation (Select all)
	selectOpInitial, err := selectClient.Select(&bridgeModelInstance)
	suite.Require().NoError(err, "Failed to generate initial select op")
	// 2. Transact
	replyInitial, err := selectClient.Transact(ctx, selectOpInitial...)
	suite.Require().NoError(err, "Initial transact failed")
	// 3. Check Operation Results
	_, err = ovsdb.CheckOperationResults(replyInitial, selectOpInitial)
	suite.Require().NoError(err, "Error in initial transact results")
	// 4. Parse Results
	err = selectClient.GetSelectResults(selectOpInitial, replyInitial, &initialBridges)
	suite.Require().NoError(err, "Initial GetSelectResults failed")
	suite.Require().Empty(initialBridges, "Should be no bridges initially")

	// ===== Create Bridges (using the standard client with monitor for helper) =====
	// Bridge 1
	uuid1, err := suite.createBridge(bridgeName1, map[string]string{"owner": "test", "type": "main"}, nil)
	suite.Require().NoError(err)
	// Bridge 2
	uuid2, err := suite.createBridge(bridgeName2, map[string]string{"owner": "test", "type": "secondary"}, nil)
	suite.Require().NoError(err)
	// Bridge 3 (Unique name, shares owner with bridge 1)
	uuid3, err := suite.createBridge(bridgeName3, map[string]string{"owner": "test", "type": "extra"}, nil)
	suite.Require().NoError(err)

	// Allow some time for OVSDB to process creates before proceeding with selects
	time.Sleep(500 * time.Millisecond)

	// ===== Post-Creation Checks (using selectClient) =====

	// Test Select without conditions (using new API)
	var bridges []*bridgeType
	selectOpAllPostCreate, err := selectClient.Select(&bridgeModelInstance)
	suite.Require().NoError(err, "Failed to generate select all post-create op")
	replyAllPostCreate, err := selectClient.Transact(ctx, selectOpAllPostCreate...)
	suite.Require().NoError(err, "Transact failed for select all post-create")
	_, err = ovsdb.CheckOperationResults(replyAllPostCreate, selectOpAllPostCreate)
	suite.Require().NoError(err, "Error in transact results for select all post-create")
	err = selectClient.GetSelectResults(selectOpAllPostCreate, replyAllPostCreate, &bridges)
	suite.Require().NoError(err)
	suite.Require().Len(bridges, 3, "Select without conditions should return three bridges after creation")

	// Test Select with conditions for br-sel2
	var specificBridges []*bridgeType
	modelConditions := []model.Condition{{
		Field:    &bridgeModelInstance.Name,
		Function: ovsdb.ConditionEqual,
		Value:    bridgeName2,
	}}
	selectOpSpecific, err := selectClient.WhereAll(&bridgeModelInstance, modelConditions...).Select(&bridgeModelInstance)
	suite.Require().NoError(err, "Failed to generate select specific op")
	replySpecific, err := selectClient.Transact(ctx, selectOpSpecific...)
	suite.Require().NoError(err, "Transact failed for select specific")
	_, err = ovsdb.CheckOperationResults(replySpecific, selectOpSpecific)
	suite.Require().NoError(err, "Error in transact results for select specific")
	err = selectClient.GetSelectResults(selectOpSpecific, replySpecific, &specificBridges)
	suite.Require().NoError(err)
	suite.Require().Len(specificBridges, 1, "Select with condition for br-sel2 should return one bridge")
	suite.Require().Equal(bridgeName2, specificBridges[0].Name, "Select (br-sel2) returned wrong bridge name")
	suite.Require().Equal(uuid2, specificBridges[0].UUID, "Select (br-sel2) returned wrong bridge UUID")

	// ===== Test Select with Multiple Conditions =====
	var multiCondBridges []*bridgeType
	multiConditions := []model.Condition{
		{
			Field:    &bridgeModelInstance.Name, // Condition 1: Name == "br-sel1"
			Function: ovsdb.ConditionEqual,
			Value:    bridgeName1,
		},
		{
			Field:    &bridgeModelInstance.ExternalIDs, // Condition 2: external_ids includes {"type": "main"}
			Function: ovsdb.ConditionIncludes,
			Value:    map[string]string{"type": "main"},
		},
	}
	selectOpMulti, err := selectClient.WhereAll(&bridgeModelInstance, multiConditions...).Select(&bridgeModelInstance)
	suite.Require().NoError(err, "Failed to generate multi-condition select op")
	replyMulti, err := selectClient.Transact(ctx, selectOpMulti...)
	suite.Require().NoError(err, "Transact failed for multi-condition select")
	_, err = ovsdb.CheckOperationResults(replyMulti, selectOpMulti)
	suite.Require().NoError(err, "Error in transact results for multi-condition select")
	err = selectClient.GetSelectResults(selectOpMulti, replyMulti, &multiCondBridges)
	suite.Require().NoError(err, "GetSelectResults with multiple conditions failed")
	suite.Require().Len(multiCondBridges, 1, "Select with multiple conditions should return exactly one bridge")
	suite.Require().Equal(bridgeName1, multiCondBridges[0].Name, "Multi-condition select returned wrong bridge name")
	suite.Require().Equal(uuid1, multiCondBridges[0].UUID, "Multi-condition select returned wrong bridge UUID")
	suite.Require().Equal("test", multiCondBridges[0].ExternalIDs["owner"], "Multi-condition select returned bridge with wrong owner")
	suite.Require().Equal("main", multiCondBridges[0].ExternalIDs["type"], "Multi-condition select returned bridge with wrong type")

	// ===== Test Select with Specific Columns =====
	var partialBridgeResult []*bridgeType
	selectOpPartial, err := selectClient.WhereAll(&bridgeModelInstance, multiConditions...).Select(&bridgeModelInstance, &bridgeModelInstance.Name, &bridgeModelInstance.Ports)
	suite.Require().NoError(err, "Failed to generate partial select op")
	replyPartial, err := selectClient.Transact(ctx, selectOpPartial...)
	suite.Require().NoError(err, "Transact failed for partial select")
	_, err = ovsdb.CheckOperationResults(replyPartial, selectOpPartial)
	suite.Require().NoError(err, "Error in transact results for partial select")
	err = selectClient.GetSelectResults(selectOpPartial, replyPartial, &partialBridgeResult)
	suite.Require().NoError(err, "GetSelectResults with partial columns failed")
	suite.Require().Len(partialBridgeResult, 1, "Select with partial columns should return one bridge")
	// Verify selected fields are populated
	suite.Require().Equal(uuid1, partialBridgeResult[0].UUID, "Partial select bridge has wrong UUID") // _uuid is always included
	suite.Require().Equal(bridgeName1, partialBridgeResult[0].Name, "Partial select bridge has wrong name")
	suite.Require().NotNil(partialBridgeResult[0].Ports, "Partial select bridge should have non-nil Ports")
	// Verify non-selected fields are zero-value
	suite.Require().Empty(partialBridgeResult[0].ExternalIDs, "Partial select bridge should have empty ExternalIDs")
	suite.Require().Empty(partialBridgeResult[0].OtherConfig, "Partial select bridge should have empty OtherConfig")
	suite.Require().Nil(partialBridgeResult[0].FailMode, "Partial select bridge should have nil BridgeFailMode")

	// ===== Test Select with Invalid Field Pointer =====
	_, err = selectClient.Select(&bridgeModelInstance, &bridgeModelInstance.Name, "invalid_field_pointer")
	suite.Require().Error(err, "Select with invalid field pointer should return an error")
	suite.Require().Contains(err.Error(), "failed to get column name for field pointer", "Error message for invalid field pointer is incorrect")

	// ===== Post-Deletion Checks (using selectClient) =====
	// Delete br-sel1
	deleteOps, err := selectClient.Where(&bridgeType{UUID: uuid1}).Delete()
	suite.Require().NoError(err, "Failed to create delete op for br-sel1 (uuid1)")

	ovsRows := []*ovsType{}
	// Use Select on selectClient to fetch the OVS row directly, avoiding cache dependency
	// 1. Generate Select op for Open_vSwitch table
	selectOvsOp, err := selectClient.Select(&ovsType{}) // Select all rows (should be only one)
	suite.Require().NoError(err, "Failed to generate select op for OVS row")
	// 2. Transact
	replyOvs, err := selectClient.Transact(ctx, selectOvsOp...)
	suite.Require().NoError(err, "Transact failed for select OVS row")
	// 3. Check Results
	_, err = ovsdb.CheckOperationResults(replyOvs, selectOvsOp)
	suite.Require().NoError(err, "Error in transact results for select OVS row")
	// 4. Parse Result
	err = selectClient.GetSelectResults(selectOvsOp, replyOvs, &ovsRows)
	suite.Require().NoError(err, "Failed to parse select result for OVS row")

	suite.Require().NotEmpty(ovsRows, "OVS row not found for delete mutation using Select") // Updated assertion message
	ovsRow := ovsRows[0]

	mutateOps, err := selectClient.Where(ovsRow).Mutate(ovsRow, model.Mutation{
		Field:   &ovsRow.Bridges,
		Mutator: ovsdb.MutateOperationDelete,
		Value:   []string{uuid1},
	})
	suite.Require().NoError(err, "Failed to create mutate op for br-sel1 (uuid1)")

	delTxOps := append(deleteOps, mutateOps...)
	delReply, err := selectClient.Transact(ctx, delTxOps...)
	suite.Require().NoError(err, "Deletion transaction failed")
	_, err = ovsdb.CheckOperationResults(delReply, delTxOps)
	suite.Require().NoError(err, "Error in deletion transaction results")

	// Allow some time for OVSDB to process delete before proceeding
	time.Sleep(500 * time.Millisecond)

	// Select all again, should have br-sel2 and br-sel3 (uuid3)
	var bridgesAfterDelete []*bridgeType
	// Generate Select operation (Select all)
	selectOpAfterDelete, err := selectClient.Select(&bridgeModelInstance)
	suite.Require().NoError(err, "Failed to generate select all after delete op")
	replyAfterDelete, err := selectClient.Transact(ctx, selectOpAfterDelete...)
	suite.Require().NoError(err, "Transact failed for select all after delete")
	_, err = ovsdb.CheckOperationResults(replyAfterDelete, selectOpAfterDelete)
	suite.Require().NoError(err, "Error in transact results for select all after delete")
	err = selectClient.GetSelectResults(selectOpAfterDelete, replyAfterDelete, &bridgesAfterDelete)
	suite.Require().NoError(err, "GetSelectResults after delete failed")
	suite.Require().Len(bridgesAfterDelete, 2, "Should be two bridges remaining after delete")
	// Find which one is which (order isn't guaranteed)
	foundBr2 := false
	foundBr3 := false
	for _, br := range bridgesAfterDelete {
		switch br.UUID {
		case uuid2:
			suite.Require().Equal(bridgeName2, br.Name, "Remaining bridge UUID matches br2 but name doesn't")
			foundBr2 = true
		case uuid3:
			suite.Require().Equal(bridgeName3, br.Name, "Remaining bridge UUID matches br3 (br-sel3) but name doesn't")
			foundBr3 = true
		default:
			suite.T().Errorf("Found unexpected bridge UUID after delete: %s", br.UUID)
		}
	}
	suite.Require().True(foundBr2, "Bridge br-sel2 (uuid2) not found after delete")
	suite.Require().True(foundBr3, "Bridge br-sel3 (uuid3) not found after delete")

	// Select deleted bridge (br-sel1 with uuid1) by condition, should be empty
	var deletedBridgeResult []*bridgeType
	condDeleted := []model.Condition{{
		Field:    &bridgeModelInstance.UUID, // Select by UUID to be specific
		Function: ovsdb.ConditionEqual,
		Value:    uuid1,
	}}
	selectOpDeleted, err := selectClient.WhereAll(&bridgeModelInstance, condDeleted...).Select(&bridgeModelInstance)
	suite.Require().NoError(err, "Failed to generate select deleted op")
	replyDeleted, err := selectClient.Transact(ctx, selectOpDeleted...)
	suite.Require().NoError(err, "Transact failed for select deleted")
	_, err = ovsdb.CheckOperationResults(replyDeleted, selectOpDeleted)
	suite.Require().NoError(err, "Error in transact results for select deleted")
	err = selectClient.GetSelectResults(selectOpDeleted, replyDeleted, &deletedBridgeResult)
	suite.Require().NoError(err, "GetSelectResults for deleted bridge failed")
	suite.Require().Empty(deletedBridgeResult, "Select for deleted bridge should return empty result")

	// Select remaining bridge (br-sel2) by condition, should return one
	var remainingBridgeResult []*bridgeType
	condRemaining := []model.Condition{{
		Field:    &bridgeModelInstance.Name,
		Function: ovsdb.ConditionEqual,
		Value:    bridgeName2,
	}}
	selectOpRemaining, err := selectClient.WhereAll(&bridgeModelInstance, condRemaining...).Select(&bridgeModelInstance)
	suite.Require().NoError(err, "Failed to generate select remaining op")
	replyRemaining, err := selectClient.Transact(ctx, selectOpRemaining...)
	suite.Require().NoError(err, "Transact failed for select remaining")
	_, err = ovsdb.CheckOperationResults(replyRemaining, selectOpRemaining)
	suite.Require().NoError(err, "Error in transact results for select remaining")
	err = selectClient.GetSelectResults(selectOpRemaining, replyRemaining, &remainingBridgeResult)
	suite.Require().NoError(err, "GetSelectResults for remaining bridge failed")
	suite.Require().Len(remainingBridgeResult, 1, "Select for remaining bridge should return one result")
	suite.Require().Equal(bridgeName2, remainingBridgeResult[0].Name)
	suite.Require().Equal(uuid2, remainingBridgeResult[0].UUID)

	// Select the other remaining bridge (br-sel3 with uuid3) by multi-condition
	var otherRemainingBridgeResult []*bridgeType
	condOtherRemaining := []model.Condition{
		{
			Field:    &bridgeModelInstance.Name,
			Function: ovsdb.ConditionEqual,
			Value:    bridgeName3, // br-sel3
		},
		{
			Field:    &bridgeModelInstance.ExternalIDs,
			Function: ovsdb.ConditionIncludes,
			Value:    map[string]string{"owner": "test"},
		},
	}
	selectOpOtherRemaining, err := selectClient.WhereAll(&bridgeModelInstance, condOtherRemaining...).Select(&bridgeModelInstance)
	suite.Require().NoError(err, "Failed to generate select other remaining op")
	replyOtherRemaining, err := selectClient.Transact(ctx, selectOpOtherRemaining...)
	suite.Require().NoError(err, "Transact failed for select other remaining")
	_, err = ovsdb.CheckOperationResults(replyOtherRemaining, selectOpOtherRemaining)
	suite.Require().NoError(err, "Error in transact results for select other remaining")
	err = selectClient.GetSelectResults(selectOpOtherRemaining, replyOtherRemaining, &otherRemainingBridgeResult)
	suite.Require().NoError(err, "GetSelectResults for other remaining bridge failed")
	suite.Require().Len(otherRemainingBridgeResult, 1, "Select for other remaining bridge should return one result")
	suite.Require().Equal(bridgeName3, otherRemainingBridgeResult[0].Name)
	suite.Require().Equal(uuid3, otherRemainingBridgeResult[0].UUID)

	// Select WhereAny by multi-condition
	var whereAnyBridgeResult []*bridgeType
	condWhereAny := []model.Condition{
		{
			Field:    &bridgeModelInstance.Name,
			Function: ovsdb.ConditionEqual,
			Value:    bridgeName3, // br-sel3
		},
		{
			Field:    &bridgeModelInstance.Name,
			Function: ovsdb.ConditionEqual,
			Value:    bridgeName2,
		},
	}
	selectOpWhereAny, err := selectClient.WhereAny(&bridgeModelInstance, condWhereAny...).Select(&bridgeModelInstance)
	suite.Require().NoError(err, "Failed to generate select where any op")
	replyWhereAny, err := selectClient.Transact(ctx, selectOpWhereAny...)
	suite.Require().NoError(err, "Transact failed for select where any")
	_, err = ovsdb.CheckOperationResults(replyWhereAny, selectOpWhereAny)
	suite.Require().NoError(err, "Error in transact results for select where any")
	err = selectClient.GetSelectResults(selectOpWhereAny, replyWhereAny, &whereAnyBridgeResult)
	suite.Require().NoError(err, "GetSelectResults for where any bridge failed")
	suite.Require().Len(whereAnyBridgeResult, 2, "Select for where any bridge should return all remaining result")

	// ===== Test Multiple Selects in One Transaction =====
	var multiSelectBridges []*bridgeType
	var multiSelectOvs []*ovsType

	selectOpBridges, err := selectClient.Select(&bridgeType{})
	suite.Require().NoError(err, "Failed to generate multi-select bridge op")

	selectOpOvs, err := selectClient.Select(&ovsType{})
	suite.Require().NoError(err, "Failed to generate multi-select ovs op")

	allOps := append(selectOpBridges, selectOpOvs...)

	replyMultiSelect, err := selectClient.Transact(ctx, allOps...)
	suite.Require().NoError(err, "Transact failed for multi-select")
	_, err = ovsdb.CheckOperationResults(replyMultiSelect, allOps)
	suite.Require().NoError(err, "Error in transact results for multi-select")

	err = selectClient.GetSelectResults(allOps, replyMultiSelect, &multiSelectBridges)
	suite.Require().NoError(err, "GetSelectResults for multi-select failed")
	err = selectClient.GetSelectResults(allOps, replyMultiSelect, &multiSelectOvs)
	suite.Require().NoError(err, "GetSelectResults for multi-select failed")

	suite.Require().Len(multiSelectBridges, 2, "Multi-select should return two bridges")
	suite.Require().Len(multiSelectOvs, 1, "Multi-select should return one OVS row")
	suite.NotEmpty(multiSelectOvs[0].UUID, "OVS row from multi-select should have a UUID")

	// Cleanup is handled by TearDownTest
}
