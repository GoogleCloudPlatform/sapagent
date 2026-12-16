/*
Copyright 2022 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package hana

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/protobuf/testing/protocmp"
	"github.com/GoogleCloudPlatform/sapagent/internal/databaseconnector"
	"github.com/GoogleCloudPlatform/sapagent/internal/sapcontrolclient"
	"github.com/GoogleCloudPlatform/sapagent/internal/sapcontrolclient/test/sapcontrolclienttest"
	"github.com/GoogleCloudPlatform/sapagent/internal/system"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"

	mrpb "google.golang.org/genproto/googleapis/monitoring/v3"
	cpb "github.com/GoogleCloudPlatform/sapagent/protos/configuration"
	iipb "github.com/GoogleCloudPlatform/sapagent/protos/instanceinfo"
	sapb "github.com/GoogleCloudPlatform/sapagent/protos/sapapp"
)

func TestMain(t *testing.M) {
	log.SetupLoggingForTest()
	os.Exit(t.Run())
}

var (
	defaultSAPInstance = &sapb.SAPInstance{
		Sapsid:         "TST",
		InstanceNumber: "00",
		ServiceName:    "test-service",
		Type:           sapb.InstanceType_HANA,
		Site:           sapb.InstanceSite_HANA_PRIMARY,
		HanaHaMembers:  []string{"test-instance-1", "test-instance-2"},
		HanaDbUser:     "test-user",
		HanaDbPassword: "test-pass",
	}

	defaultUserstoreSAPInstance = &sapb.SAPInstance{
		Sapsid:          "TST",
		InstanceNumber:  "00",
		InstanceId:      "HDB00",
		User:            "tstadm",
		ServiceName:     "test-service",
		Type:            sapb.InstanceType_HANA,
		Site:            sapb.InstanceSite_HANA_PRIMARY,
		HanaHaMembers:   []string{"test-instance-1", "test-instance-2"},
		HdbuserstoreKey: "test-key",
	}

	defaultConfig = &cpb.Configuration{
		CollectionConfiguration: &cpb.CollectionConfiguration{
			CollectProcessMetrics:   false,
			ProcessMetricsFrequency: 5,
		},
		CloudProperties: &iipb.CloudProperties{
			ProjectId:        "test-project",
			InstanceId:       "test-instance",
			Zone:             "test-zone",
			InstanceName:     "test-instance",
			Image:            "test-image",
			NumericProjectId: "123456",
		},
	}

	defaultInstanceProperties = &InstanceProperties{
		Config:      defaultConfig,
		SAPInstance: defaultSAPInstance,
	}

	defaultUserstoreInstanceProperties = &InstanceProperties{
		Config:      defaultConfig,
		SAPInstance: defaultUserstoreSAPInstance,
	}

	defaultAPIInstanceProperties = &InstanceProperties{
		Config:      defaultConfig,
		SAPInstance: defaultSAPInstance,
	}

	instancePropertiesWithReplication = &InstanceProperties{
		Config:            defaultConfig,
		SAPInstance:       defaultSAPInstance,
		ReplicationConfig: defaultReplicationConfig,
	}

	instancePropertiesWithReplicationDisabled = &InstanceProperties{
		Config:            defaultConfig,
		SAPInstance:       defaultSAPInstance,
		ReplicationConfig: replicationConfigForStandaloneInstance,
	}

	instancePropertiesWithReplicationRefreshFailure = &InstanceProperties{
		Config:            defaultConfig,
		SAPInstance:       defaultSAPInstance,
		ReplicationConfig: replicationConfigForRefreshFailure,
	}

	defaultReplicationConfig = func(ctx context.Context, user, sid, instID string, sapSystemInterface system.SapSystemDiscoveryInterface) (int, int64, *sapb.HANAReplicaSite, error) {
		return 1, 1, nil, nil
	}

	replicationConfigForStandaloneInstance = func(ctx context.Context, user, sid, instID string, sapSystemInterface system.SapSystemDiscoveryInterface) (int, int64, *sapb.HANAReplicaSite, error) {
		return 0, 1, nil, nil
	}

	replicationConfigForRefreshFailure = func(ctx context.Context, user, sid, instID string, sapSystemInterface system.SapSystemDiscoveryInterface) (int, int64, *sapb.HANAReplicaSite, error) {
		return 0, 1, nil, cmpopts.AnyError
	}

	defaultSapControlOutput = `OK
		0 name: hdbdaemon
		0 dispstatus: GREEN
		0 pid: 111
		1 name: hdbcompileserver
		1 dispstatus: GREEN
		1 pid: 222
		2 name: hdbindexserver
		2 dispstatus: GREEN
		2 pid: 333
		3 name: hdbnameserver
		3 dispstatus: GREEN
		3 pid: 444
		4 name: hdbpreprocessor
		4 dispstatus: GREEN
		4 pid: 555
		5 name: hdbwebdispatcher
		5 dispstatus: GREEN
		5 pid: 666
		6 name: hdbxsengine
		6 dispstatus: GREEN
		6 pid: 777`
)

type fakeRunner struct {
	stdOut, stdErr string
	exitCode       int
	err            error
}

func (f *fakeRunner) RunWithEnv() (string, string, int, error) {
	return f.stdOut, f.stdErr, f.exitCode, f.err
}

type fakeHDBError struct {
	msg  string
	code int
}

func (e *fakeHDBError) Error() string   { return e.msg }
func (e *fakeHDBError) StmtNo() int     { return 0 }
func (e *fakeHDBError) Code() int       { return e.code }
func (e *fakeHDBError) Position() int   { return 0 }
func (e *fakeHDBError) Level() int      { return 1 }
func (e *fakeHDBError) Text() string    { return e.msg }
func (e *fakeHDBError) IsWarning() bool { return false }
func (e *fakeHDBError) IsError() bool   { return true }
func (e *fakeHDBError) IsFatal() bool   { return false }

type fakeQueryRows struct {
	nextCalls int
	err       error
	closed    bool
	closeErr  error
}

func (f *fakeQueryRows) Next() bool {
	f.nextCalls++
	return f.nextCalls == 1
}

func (f *fakeQueryRows) Err() error {
	return f.err
}

func (f *fakeQueryRows) Close() error {
	f.closed = true
	return f.closeErr
}

type fakeDBHandle struct {
	pingErr   error
	queryRows hanaQueryRows
	queryErr  error
	closed    bool
	closeErr  error
	gotQuery  string
}

func (f *fakeDBHandle) Ping(ctx context.Context) error {
	return f.pingErr
}

func (f *fakeDBHandle) Query(ctx context.Context, query string) (hanaQueryRows, error) {
	f.gotQuery = query
	return f.queryRows, f.queryErr
}

func (f *fakeDBHandle) Close() error {
	f.closed = true
	return f.closeErr
}

func TestCollectHANAServiceMetrics(t *testing.T) {
	tests := []struct {
		name               string
		fakeClient         sapcontrolclienttest.Fake
		wantMetricCount    int
		wantErr            error
		instanceProperties *InstanceProperties
	}{
		{
			name: "SuccessWebmethod",
			fakeClient: sapcontrolclienttest.Fake{
				Processes: []sapcontrolclient.OSProcess{
					{Name: "hdbdaemon", Dispstatus: "SAPControl-GREEN", Pid: 9609},
					{Name: "hdbcompileserver", Dispstatus: "SAPControl-GREEN", Pid: 9972},
					{Name: "hdbindexserver", Dispstatus: "SAPControl-GREEN", Pid: 10013},
					{Name: "hdbnameserver", Dispstatus: "SAPControl-GREEN", Pid: 9642},
					{Name: "hdbpreprocessor", Dispstatus: "SAPControl-GREEN", Pid: 9975},
					{Name: "hdbwebdispatcher", Dispstatus: "SAPControl-GREEN", Pid: 666},
					{Name: "hdbxsengine", Dispstatus: "SAPControl-GREEN", Pid: 777},
				},
			},
			wantMetricCount:    7,
			instanceProperties: defaultAPIInstanceProperties,
		},
		{
			name:               "FailureWebmethodGetProcessList",
			fakeClient:         sapcontrolclienttest.Fake{ErrGetProcessList: cmpopts.AnyError},
			wantMetricCount:    0,
			wantErr:            cmpopts.AnyError,
			instanceProperties: defaultAPIInstanceProperties,
		},
		{
			name: "EmptyProcessList",
			fakeClient: sapcontrolclienttest.Fake{
				Processes: []sapcontrolclient.OSProcess{},
			},
			wantMetricCount:    0,
			instanceProperties: defaultAPIInstanceProperties,
		},
		{
			name: "MetricsSkipped",
			fakeClient: sapcontrolclienttest.Fake{
				Processes: []sapcontrolclient.OSProcess{
					{Name: "hdbdaemon", Dispstatus: "SAPControl-GREEN", Pid: 9609},
					{Name: "hdbcompileserver", Dispstatus: "SAPControl-GREEN", Pid: 9972},
					{Name: "hdbindexserver", Dispstatus: "SAPControl-GREEN", Pid: 10013},
					{Name: "hdbnameserver", Dispstatus: "SAPControl-GREEN", Pid: 9642},
					{Name: "hdbpreprocessor", Dispstatus: "SAPControl-GREEN", Pid: 9975},
					{Name: "hdbwebdispatcher", Dispstatus: "SAPControl-GREEN", Pid: 666},
				},
			},
			instanceProperties: &InstanceProperties{
				SAPInstance: defaultSAPInstance,
				Config: &cpb.Configuration{
					CollectionConfiguration: &cpb.CollectionConfiguration{
						ProcessMetricsToSkip: []string{servicePath},
					},
				},
				SkippedMetrics: map[string]bool{servicePath: true},
			},
			wantMetricCount: 0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			metrics, err := collectHANAServiceMetrics(context.Background(), test.instanceProperties, test.fakeClient)
			if len(metrics) != test.wantMetricCount {
				t.Errorf("collectHANAServiceMetrics() metric count mismatch, got: %v want: %v.", len(metrics), test.wantMetricCount)
			}
			if !cmp.Equal(err, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("collectHANAServiceMetrics() gotErr: %v wantErr: %v.", err, test.wantErr)
			}
		})
	}
}

func TestRunHANAQuery(t *testing.T) {
	successOutput := `| D |
	| - |
	| X |
	1 row selected (overall time 1187 usec; server time 509 usec)`

	tests := []struct {
		name           string
		fakeExec       commandlineexecutor.Execute
		ip             *InstanceProperties
		wantQueryState queryState
		wantErr        error
	}{
		{
			name: "Success",
			fakeExec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut:   successOutput,
					ExitCode: 0,
				}
			},
			ip: defaultUserstoreInstanceProperties,
			wantQueryState: queryState{
				state:       0,
				overallTime: 1187,
				serverTime:  509,
			},
			wantErr: nil,
		},
		{
			name: "NonZeroState",
			fakeExec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut:   successOutput,
					ExitCode: 100,
				}
			},
			ip: defaultUserstoreInstanceProperties,
			wantQueryState: queryState{
				state:       100,
				overallTime: 1187,
				serverTime:  509,
			},
			wantErr: nil,
		},
		{
			name: "ExitCodeZeroWithError",
			fakeExec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut:   "(overall time 10 usec; server time 10 usec)",
					StdErr:   "Not Found.",
					ExitCode: 0,
					Error:    cmpopts.AnyError,
				}
			},
			ip: defaultUserstoreInstanceProperties,
			wantQueryState: queryState{
				state:       0,
				overallTime: 10,
				serverTime:  10,
			},
			wantErr: nil,
		},
		{
			name: "ParseOverallTimeFailure",
			ip:   defaultUserstoreInstanceProperties,
			fakeExec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut:   "(overall time invalid-int; server time 509 usec).",
					ExitCode: 0,
				}
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "ParseServerTimeFailure",
			ip:   defaultUserstoreInstanceProperties,
			fakeExec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut:   "(overall time 1187 usec; server time invalid-int)",
					ExitCode: 128,
				}
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "IntegerOverflow",
			ip:   defaultUserstoreInstanceProperties,
			fakeExec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdOut:   "(overall time 100000000000000000000 usec; server time 10 usec)",
					ExitCode: 0,
				}
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "AuthenticationFailed",
			ip: &InstanceProperties{
				Config:      defaultConfig,
				SAPInstance: defaultUserstoreSAPInstance,
			},
			fakeExec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				return commandlineexecutor.Result{
					StdErr:   "* 10: authentication failed SQLSTATE: 28000\n",
					ExitCode: 3,
				}
			},
			wantErr: cmpopts.AnyError,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gotQueryState, gotErr := runHANAQuery(context.Background(), test.ip, test.fakeExec)

			if !cmp.Equal(gotErr, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("runHANAQuery(), gotErr: %v wantErr: %v.", gotErr, test.wantErr)
			}

			if diff := cmp.Diff(test.wantQueryState, gotQueryState, cmp.AllowUnexported(queryState{})); diff != "" {
				t.Errorf("runHANAQuery(), diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCollectHANAQueryMetrics(t *testing.T) {
	fakeExec := func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
		return commandlineexecutor.Result{
			StdOut:   "1 row selected (overall time 1187 usec; server time 509 usec)",
			ExitCode: 0,
		}
	}
	got, _ := collectHANAQueryMetrics(t.Context(), defaultUserstoreInstanceProperties, fakeExec)
	if len(got) != 3 {
		t.Errorf("collectHANAQueryMetrics(), got: %d want: 3.", len(got))
	}
}

func TestCollectHANAQueryMetricsWithMaxFailCounts(t *testing.T) {
	fakeExec := func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
		return commandlineexecutor.Result{
			StdErr:   "* 10: authentication failed SQLSTATE: 28000\n",
			ExitCode: 3,
		}
	}
	ip := &InstanceProperties{
		Config:             defaultConfig,
		SAPInstance:        defaultUserstoreSAPInstance,
		HANAQueryFailCount: 0,
	}

	for i := 0; i < 3; i++ {
		got, _ := collectHANAQueryMetrics(t.Context(), ip, fakeExec)
		switch i {
		case 0, 1:
			ts := got[0].GetPoints()[0].GetInterval().GetEndTime()
			want := []*mrpb.TimeSeries{createMetrics(ip, queryStatePath, nil, ts, int64(1))}
			if cmp.Diff(got[0], want[0], protocmp.Transform()) != "" {
				t.Errorf("collectHANAQueryMetrics(), got: %v want: %v.", got, want)
			}
		default:
			if got != nil {
				t.Errorf("collectHANAQueryMetrics(), got: %v want: nil.", got)
			}
		}
	}
}

func TestRunHANAQueryPasswordUsesDBConnectorWithoutSubprocess(t *testing.T) {
	const secretPass = "super-secret-pass"
	fakeRows := &fakeQueryRows{}
	fakeDB := &fakeDBHandle{queryRows: fakeRows}
	var gotParams databaseconnector.Params
	execCalled := false
	fakeExec := func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
		execCalled = true
		return commandlineexecutor.Result{}
	}

	ip := &InstanceProperties{
		Config: defaultConfig,
		SAPInstance: &sapb.SAPInstance{
			Sapsid:         "TST",
			InstanceNumber: "00",
			InstanceId:     "HDB00",
			User:           "tstadm",
			HanaDbUser:     "test-user",
			HanaDbPassword: secretPass,
		},
		createDBHandle: func(ctx context.Context, params databaseconnector.Params) (hanaDBHandle, error) {
			gotParams = params
			return fakeDB, nil
		},
	}

	gotState, err := runHANAQuery(t.Context(), ip, fakeExec)
	if err != nil {
		t.Fatalf("runHANAQuery() returned unexpected error: %v", err)
	}
	if execCalled {
		t.Errorf("runHANAQuery() invoked subprocess executor for password auth, want no subprocess invocation")
	}

	wantParams := databaseconnector.Params{
		Host:     "localhost",
		Port:     "30015",
		Username: "test-user",
		Password: secretPass,
	}
	if diff := cmp.Diff(wantParams, gotParams); diff != "" {
		t.Errorf("runHANAQuery() databaseconnector.Params diff (-want +got):\n%s", diff)
	}
	if gotState.state != 0 {
		t.Errorf("runHANAQuery() state = %d, want 0", gotState.state)
	}
	if gotState.overallTime < 0 || gotState.serverTime < 0 || gotState.serverTime > gotState.overallTime {
		t.Errorf("runHANAQuery() timings = (overall=%d, server=%d), want 0 <= server <= overall", gotState.overallTime, gotState.serverTime)
	}
	if fakeDB.gotQuery != hanaQuery {
		t.Errorf("runHANAQuery() query = %q, want %q", fakeDB.gotQuery, hanaQuery)
	}
	if fakeRows.nextCalls != 2 {
		t.Errorf("runHANAQuery() rows.Next() calls = %d, want 2", fakeRows.nextCalls)
	}
	if !fakeRows.closed {
		t.Errorf("runHANAQuery() rows.Close() called = false, want true")
	}
	if !fakeDB.closed {
		t.Errorf("runHANAQuery() db.Close() called = false, want true")
	}
}

func TestRunHANAQueryHDBUserstoreUsesSafeArgs(t *testing.T) {
	const secretPass = "must-not-appear-in-argv"
	var gotCmd commandlineexecutor.Params
	fakeExec := func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
		gotCmd = params
		return commandlineexecutor.Result{
			StdOut:   "1 row selected (overall time 1187 usec; server time 509 usec)",
			ExitCode: 0,
		}
	}

	ip := &InstanceProperties{
		Config: defaultConfig,
		SAPInstance: &sapb.SAPInstance{
			Sapsid:          "TST",
			InstanceNumber:  "00",
			InstanceId:      "HDB00",
			User:            "tstadm",
			HdbuserstoreKey: "MYKEY",
			HanaDbUser:      "test-user",
			HanaDbPassword:  secretPass,
		},
	}

	if _, err := runHANAQuery(t.Context(), ip, fakeExec); err != nil {
		t.Fatalf("runHANAQuery() returned unexpected error: %v", err)
	}

	wantCmd := commandlineexecutor.Params{
		Executable: "/usr/sap/TST/HDB00/exe/hdbsql",
		Args:       []string{"-U", "MYKEY", "-j", hanaQuery},
		User:       "tstadm",
	}
	if diff := cmp.Diff(wantCmd, gotCmd); diff != "" {
		t.Errorf("runHANAQuery() hdbsql params diff (-want +got):\n%s", diff)
	}
	for _, arg := range gotCmd.Args {
		if arg == "-p" || strings.Contains(arg, secretPass) {
			t.Errorf("runHANAQuery() hdbsql arg %q exposes password flag or credential", arg)
		}
	}
	if strings.Contains(gotCmd.ArgsToSplit, "-p") || strings.Contains(gotCmd.ArgsToSplit, secretPass) {
		t.Errorf("runHANAQuery() hdbsql ArgsToSplit %q exposes password flag or credential", gotCmd.ArgsToSplit)
	}
}

func TestRunHANAQueryViaDBConnectorErrors(t *testing.T) {
	authErr := &fakeHDBError{msg: "SQL Error 10 - authentication failed", code: 10}
	transientErr := errors.New("connection refused")

	tests := []struct {
		name           string
		createErr      error
		pingErr        error
		queryErr       error
		rowsErr        error
		hasRows        bool
		wantFailCount  int64
		wantDBClosed   bool
		wantRowsClosed bool
	}{
		{
			name:          "CreateDBHandleError",
			createErr:     transientErr,
			wantFailCount: 0,
			wantDBClosed:  false,
		},
		{
			name:          "CreateDBHandleAuthError",
			createErr:     authErr,
			wantFailCount: 1,
			wantDBClosed:  false,
		},
		{
			name:          "PingError",
			pingErr:       transientErr,
			wantFailCount: 0,
			wantDBClosed:  true,
		},
		{
			name:          "PingAuthError",
			pingErr:       authErr,
			wantFailCount: 1,
			wantDBClosed:  true,
		},
		{
			name:          "QueryError",
			queryErr:      transientErr,
			wantFailCount: 0,
			wantDBClosed:  true,
		},
		{
			name:          "QueryAuthError",
			queryErr:      authErr,
			wantFailCount: 1,
			wantDBClosed:  true,
		},
		{
			name:          "NilRowsError",
			wantFailCount: 0,
			wantDBClosed:  true,
		},
		{
			name:           "RowsIterationError",
			hasRows:        true,
			rowsErr:        transientErr,
			wantFailCount:  0,
			wantDBClosed:   true,
			wantRowsClosed: true,
		},
		{
			name:           "RowsIterationAuthError",
			hasRows:        true,
			rowsErr:        authErr,
			wantFailCount:  1,
			wantDBClosed:   true,
			wantRowsClosed: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var fakeRows *fakeQueryRows
			var queryRows hanaQueryRows
			if tc.hasRows {
				fakeRows = &fakeQueryRows{err: tc.rowsErr}
				queryRows = fakeRows
			}
			fakeDB := &fakeDBHandle{
				pingErr:   tc.pingErr,
				queryErr:  tc.queryErr,
				queryRows: queryRows,
			}
			ip := &InstanceProperties{
				Config:      defaultConfig,
				SAPInstance: defaultSAPInstance,
				createDBHandle: func(ctx context.Context, params databaseconnector.Params) (hanaDBHandle, error) {
					if tc.createErr != nil {
						return nil, tc.createErr
					}
					return fakeDB, nil
				},
			}
			execCalled := false
			fakeExec := func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				execCalled = true
				return commandlineexecutor.Result{}
			}

			_, err := runHANAQuery(t.Context(), ip, fakeExec)
			if err == nil {
				t.Errorf("runHANAQuery(%s) error = nil, want non-nil error", tc.name)
			}
			if execCalled {
				t.Errorf("runHANAQuery(%s) invoked subprocess executor, want no subprocess invocation", tc.name)
			}
			if ip.HANAQueryFailCount != tc.wantFailCount {
				t.Errorf("runHANAQuery(%s) HANAQueryFailCount = %d, want %d", tc.name, ip.HANAQueryFailCount, tc.wantFailCount)
			}
			if fakeDB.closed != tc.wantDBClosed {
				t.Errorf("runHANAQuery(%s) db.Close() called = %v, want %v", tc.name, fakeDB.closed, tc.wantDBClosed)
			}
			if fakeRows != nil && fakeRows.closed != tc.wantRowsClosed {
				t.Errorf("runHANAQuery(%s) rows.Close() called = %v, want %v", tc.name, fakeRows.closed, tc.wantRowsClosed)
			}
		})
	}
}

func TestCollectHANAQueryMetricsViaDBConnector(t *testing.T) {
	fakeRows := &fakeQueryRows{}
	fakeDB := &fakeDBHandle{queryRows: fakeRows}
	ip := &InstanceProperties{
		Config:      defaultConfig,
		SAPInstance: defaultSAPInstance,
		createDBHandle: func(ctx context.Context, params databaseconnector.Params) (hanaDBHandle, error) {
			return fakeDB, nil
		},
	}
	fakeExec := func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
		t.Fatalf("collectHANAQueryMetrics() unexpectedly invoked subprocess %q", params.Executable)
		return commandlineexecutor.Result{}
	}

	got, err := collectHANAQueryMetrics(t.Context(), ip, fakeExec)
	if err != nil {
		t.Fatalf("collectHANAQueryMetrics() returned unexpected error: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("collectHANAQueryMetrics() metric count = %d, want 3", len(got))
	}
	if gotState := got[0].GetPoints()[0].GetValue().GetInt64Value(); gotState != 0 {
		t.Errorf("collectHANAQueryMetrics() query state = %d, want 0", gotState)
	}
}

func TestCollectHANAQueryMetricsViaDBConnectorMaxFailCounts(t *testing.T) {
	authErr := &fakeHDBError{msg: "SQL Error 10 - authentication failed", code: 10}
	createCalls := 0
	ip := &InstanceProperties{
		Config:             defaultConfig,
		SAPInstance:        defaultSAPInstance,
		HANAQueryFailCount: 0,
		createDBHandle: func(ctx context.Context, params databaseconnector.Params) (hanaDBHandle, error) {
			createCalls++
			return &fakeDBHandle{pingErr: authErr}, nil
		},
	}
	fakeExec := func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
		t.Fatalf("collectHANAQueryMetrics() unexpectedly invoked subprocess %q", params.Executable)
		return commandlineexecutor.Result{}
	}

	for i := 0; i < 3; i++ {
		got, err := collectHANAQueryMetrics(t.Context(), ip, fakeExec)
		if err != nil {
			t.Fatalf("collectHANAQueryMetrics() attempt %d returned unexpected error: %v", i, err)
		}
		if i < 2 {
			if len(got) != 1 {
				t.Fatalf("collectHANAQueryMetrics() attempt %d metric count = %d, want 1", i, len(got))
			}
			ts := got[0].GetPoints()[0].GetInterval().GetEndTime()
			want := createMetrics(ip, queryStatePath, nil, ts, int64(1))
			if diff := cmp.Diff(want, got[0], protocmp.Transform()); diff != "" {
				t.Errorf("collectHANAQueryMetrics() attempt %d diff (-want +got):\n%s", i, diff)
			}
		} else if got != nil {
			t.Errorf("collectHANAQueryMetrics() attempt %d = %v, want nil after max fail count", i, got)
		}
	}
	if createCalls != 2 {
		t.Errorf("collectHANAQueryMetrics() createDBHandle calls = %d, want 2", createCalls)
	}
}

func TestRunHANAQueryViaDBConnectorRedactsURLErrorPassword(t *testing.T) {
	const secretPass = "super-secret-url-pass"
	innerErr := errors.New("invalid port")
	ip := &InstanceProperties{
		Config: defaultConfig,
		SAPInstance: &sapb.SAPInstance{
			Sapsid:         "TST",
			InstanceNumber: "00",
			HanaDbUser:     "test-user",
			HanaDbPassword: secretPass,
		},
		createDBHandle: func(ctx context.Context, params databaseconnector.Params) (hanaDBHandle, error) {
			return nil, &url.Error{
				Op:  "parse",
				URL: "hdb://test-user:" + secretPass + "@localhost:30015",
				Err: innerErr,
			}
		},
	}

	_, err := runHANAQuery(t.Context(), ip, nil)
	if err == nil {
		t.Fatalf("runHANAQuery() error = nil, want non-nil error")
	}
	if !errors.Is(err, innerErr) {
		t.Errorf("errors.Is(runHANAQuery() err, %v) = false, want true (got %v)", innerErr, err)
	}
	if strings.Contains(err.Error(), secretPass) {
		t.Errorf("runHANAQuery() error %q leaked password", err.Error())
	}
}

func TestCollectHANALogUtilisationKb(t *testing.T) {
	tests := []struct {
		name                  string
		wantMetricCount       int
		wantErr               error
		instanceProperties    *InstanceProperties
		exec                  commandlineexecutor.Execute
		checkLabels           bool
		expectedDiskSizeValue string
	}{
		{
			name: "SuccessfulCollection",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "du" {
					return commandlineexecutor.Result{
						StdOut: "1234",
					}
				}
				return commandlineexecutor.Result{
					StdOut: "test_value\n 888 999",
				}
			},
			wantMetricCount:       1,
			instanceProperties:    instancePropertiesWithReplication,
			checkLabels:           true,
			expectedDiskSizeValue: "999",
		},
		{
			name: "FailedCollectionOnStandaloneInstance",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "du" {
					return commandlineexecutor.Result{
						StdOut: "1234",
					}
				}
				return commandlineexecutor.Result{
					StdOut: "test_value/n 888 999",
				}
			},
			wantMetricCount:    0,
			instanceProperties: instancePropertiesWithReplicationDisabled,
		},
		{
			name: "FailedCollectionWhenUnableToFetchReplicationSite",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "du" {
					return commandlineexecutor.Result{
						StdOut: "1234",
					}
				}
				return commandlineexecutor.Result{
					StdOut: "test_value/n 888 999",
				}
			},
			wantMetricCount:    0,
			wantErr:            cmpopts.AnyError,
			instanceProperties: instancePropertiesWithReplicationRefreshFailure,
		},
		{
			name: "FailedCollectionWhenDuCommandFails",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "du" {
					return commandlineexecutor.Result{
						Error: cmpopts.AnyError,
					}
				}
				return commandlineexecutor.Result{
					StdOut: "test_value/n 888 999",
				}
			},
			wantMetricCount:    0,
			wantErr:            cmpopts.AnyError,
			instanceProperties: instancePropertiesWithReplication,
		},
		{
			name: "FailedCollectionWhenDuCommandReturnsInvalidOutput",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "du" {
					return commandlineexecutor.Result{
						StdOut: "",
					}
				}
				return commandlineexecutor.Result{
					StdOut: "test_value/n 888 999",
				}
			},
			wantMetricCount:    0,
			wantErr:            nil,
			instanceProperties: instancePropertiesWithReplication,
		},
		{
			name: "SuccessfulCollectionWithoutLabelWhenCommandFails",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "du" {
					return commandlineexecutor.Result{
						StdOut: "1234",
					}
				}
				return commandlineexecutor.Result{
					Error: cmpopts.AnyError,
				}
			},
			wantMetricCount:       1,
			instanceProperties:    instancePropertiesWithReplication,
			checkLabels:           true,
			expectedDiskSizeValue: "",
		},
		{
			name: "SuccessfulCollectionWithoutLabelWhenCommandReturnsInvalidOutput1",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "du" {
					return commandlineexecutor.Result{
						StdOut: "1234",
					}
				}
				return commandlineexecutor.Result{
					StdOut: "test_value",
				}
			},
			wantMetricCount:       1,
			instanceProperties:    instancePropertiesWithReplication,
			checkLabels:           true,
			expectedDiskSizeValue: "",
		},
		{
			name: "SuccessfulCollectionWithoutLabelWhenCommandReturnsInvalidOutput2",
			exec: func(ctx context.Context, params commandlineexecutor.Params) commandlineexecutor.Result {
				if params.Executable == "du" {
					return commandlineexecutor.Result{
						StdOut: "1234",
					}
				}
				return commandlineexecutor.Result{
					StdOut: "test_value\n 888",
				}
			},
			wantMetricCount:       1,
			instanceProperties:    instancePropertiesWithReplication,
			checkLabels:           true,
			expectedDiskSizeValue: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			metrics, err := collectHANALogUtilisationKb(context.Background(), test.instanceProperties, test.exec)
			if len(metrics) != test.wantMetricCount {
				t.Errorf("collectHANALogUtilisationKb() metric count mismatch, got: %v want: %v.", len(metrics), test.wantMetricCount)
			}
			if !cmp.Equal(err, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("collectHANALogUtilisationKb() gotErr: %v wantErr: %v.", err, test.wantErr)
			}
			if test.checkLabels && len(metrics) > 0 {
				labels := metrics[0].GetMetric().GetLabels()
				if labels["hana_log_disk_size_kb"] != test.expectedDiskSizeValue {
					t.Errorf("collectHANALogUtilisationKb() hana_log_disk_size_kb label mismatch, got: %v want: %v.", labels["hana_log_disk_size_kb"], test.expectedDiskSizeValue)
				}
			}
		})
	}
}

func TestCollect(t *testing.T) {
	tests := []struct {
		name       string
		properties *InstanceProperties
		wantCount  int
		wantErr    error
	}{
		{
			name: "MetricCountTest",
			properties: &InstanceProperties{
				Config: defaultConfig,
				SAPInstance: &sapb.SAPInstance{
					Sapsid:         "TST",
					InstanceNumber: "00",
					HanaDbUser:     "test-user",
					HanaDbPassword: "test-pass",
				},
				SkippedMetrics: map[string]bool{
					servicePath:          true,
					logUtilisationKbPath: true,
				},
			},
			wantCount: 1, // Without HANA setup in unit test ENV, only query/state metric is generated.
			wantErr:   nil,
		},
		{
			name: "MetricCountTestUserstoreAuth",
			properties: &InstanceProperties{
				Config: defaultConfig,
				SAPInstance: &sapb.SAPInstance{
					Sapsid:          "TST",
					InstanceNumber:  "00",
					HdbuserstoreKey: "test-key",
				},
				SkippedMetrics: map[string]bool{
					servicePath:          true,
					logUtilisationKbPath: true,
				},
			},
			wantCount: 1, // Without HANA setup in unit test ENV, only query/state metric is generated.
			wantErr:   nil,
		},
		{
			name: "NoHANADBUserAndKey",
			properties: &InstanceProperties{
				Config: defaultConfig,
				SAPInstance: &sapb.SAPInstance{
					Sapsid:         "TST",
					InstanceNumber: "00",
				},
				SkippedMetrics: map[string]bool{
					servicePath:          true,
					logUtilisationKbPath: true,
				},
			},
			wantCount: 0, // Query state metric not generated without credentials.
		},
		{
			name: "NoHANADBUser",
			properties: &InstanceProperties{
				Config: defaultConfig,
				SAPInstance: &sapb.SAPInstance{
					Sapsid:         "TST",
					InstanceNumber: "00",
					HanaDbPassword: "test-pass",
				},
				SkippedMetrics: map[string]bool{
					servicePath:          true,
					logUtilisationKbPath: true,
				},
			},
			wantCount: 0, // Query state metric not generated without credentials.
		},
		{
			name: "NoHANADBPassword",
			properties: &InstanceProperties{
				Config: defaultConfig,
				SAPInstance: &sapb.SAPInstance{
					Sapsid:         "TST",
					InstanceNumber: "00",
					HanaDbUser:     "test-user",
				},
				SkippedMetrics: map[string]bool{
					servicePath:          true,
					logUtilisationKbPath: true,
				},
			},
			wantCount: 0, // Query state metric not generated without credentials.
		},
		{
			name: "HANASecondaryNode",
			properties: &InstanceProperties{
				Config: defaultConfig,
				SAPInstance: &sapb.SAPInstance{
					Sapsid:         "TST",
					InstanceNumber: "00",
					HanaDbUser:     "test-user",
					HanaDbPassword: "test-pass",
					Site:           sapb.InstanceSite_HANA_SECONDARY,
				},
				SkippedMetrics: map[string]bool{
					servicePath:          true,
					logUtilisationKbPath: true,
				},
			},
			wantCount: 0, // Query state metric not generated for HANA secondary.
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, gotErr := test.properties.Collect(context.Background())
			if len(got) != test.wantCount {
				t.Errorf("Collect(), got: %d want: %d.", len(got), test.wantCount)
			}
			if !cmp.Equal(gotErr, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("Collect(), gotErr: %v wantErr: %v.", gotErr, test.wantErr)
			}
		})
	}
}
