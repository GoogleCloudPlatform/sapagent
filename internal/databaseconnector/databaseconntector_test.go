/*
Copyright 2023 Google LLC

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

package databaseconnector

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/commandlineexecutor"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/gce/fake"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/log"
)

func TestMain(t *testing.M) {
	log.SetupLoggingForTest()
	os.Exit(t.Run())
}

func valuesFromPointerArray(dest []any) []any {
	values := make([]any, len(dest))
	for i, v := range dest {
		val := reflect.ValueOf(v)
		if val.Kind() == reflect.Ptr {
			values[i] = val.Elem().Interface()
		} else {
			return nil
		}
	}
	return values
}

func TestCreateDBHandleFailure(t *testing.T) {
	p := Params{
		Username: "fakeUser",
		Password: "fakePass",
		Host:     "fakeHost",
		Port:     "fakePort",
	}
	_, err := CreateDBHandle(context.Background(), p)
	if err == nil {
		t.Errorf("CreateDBHandle(%#v) = nil, want any error", p)
	}
}

func TestCreateDBHandleValidatesDriver(t *testing.T) {
	// CreateDBHandle() with empty arguments will still be able to validate the hdb driver and create a *sql.DB.
	// A call to Query() with this returned *DBHandle would encounter a ping error.
	p := Params{Password: "fakePass"}
	_, err := CreateDBHandle(context.Background(), p)
	if err != nil {
		t.Errorf("CreateDBHandle(%#v) = %v, want nil error", p, err)
	}
}

func TestCreateDBHandleWithSSLParams(t *testing.T) {
	tests := []struct {
		name    string
		p       Params
		wantErr error
	}{
		{
			name: "EnableSSLOnAndValidateCertificateOn",
			p: Params{
				Username:       "fakeUser",
				Password:       "fakePass",
				Host:           "fakeHost",
				Port:           "fakePort",
				EnableSSL:      true,
				HostNameInCert: "hostname",
				RootCAFile:     "/path",
			},
		},
		{
			name: "EnableSSLOffAndValidateCertificateOn",
			p: Params{
				Username:       "fakeUser",
				Password:       "fakePass",
				Host:           "fakeHost",
				Port:           "fakePort",
				EnableSSL:      false,
				HostNameInCert: "hostname",
				RootCAFile:     "/path",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := CreateDBHandle(context.Background(), test.p); err == nil {
				t.Errorf("CreateDBHandle(%#v) = nil, want any error", test.p)
			}
		})
	}
}

func TestCreateDBHandle(t *testing.T) {
	tests := []struct {
		name string
		p    Params
		want error
	}{
		{
			name: "Password",
			p:    Params{Password: "my-pass"},
		},
		{
			name: "PasswordSecret",
			p: Params{
				PasswordSecret: "my-secret",
				GCEService: &fake.TestGCE{
					GetSecretResp: []string{"fakePassword"},
					GetSecretErr:  []error{nil},
				},
			},
		},
		{
			name: "GetSecretFailure",
			p: Params{
				PasswordSecret: "my-secret",
				GCEService: &fake.TestGCE{
					GetSecretResp: []string{""},
					GetSecretErr:  []error{cmpopts.AnyError},
				},
			},
			want: cmpopts.AnyError,
		},
		{
			name: "PasswordAndSecret",
			p: Params{
				Password:       "my-pass",
				PasswordSecret: "my-secret",
				GCEService: &fake.TestGCE{
					GetSecretResp: []string{""},
					GetSecretErr:  []error{cmpopts.AnyError},
				},
			},
		},
		{
			name: "HDBUserstoreKey",
			p: Params{
				HDBUserKey: "test-key",
				SID:        "TST",
			},
		},
		{
			name: "HDBUserstoreKeyLowercaseAlnumSID",
			p: Params{
				HDBUserKey: "test-key",
				SID:        "de1",
			},
		},
		{
			name: "HDBUserstoreKeyNoSID",
			p: Params{
				HDBUserKey: "test-key",
			},
			want: cmpopts.AnyError,
		},
		{
			name: "HDBUserstoreKeyInvalidSIDTooLong",
			p: Params{
				HDBUserKey: "test-key",
				SID:        "root",
			},
			want: cmpopts.AnyError,
		},
		{
			name: "HDBUserstoreKeyInvalidSIDFlagInjection",
			p: Params{
				HDBUserKey: "test-key",
				SID:        "-u",
			},
			want: cmpopts.AnyError,
		},
		{
			name: "HDBUserstoreKeyInvalidSIDLeadingDigit",
			p: Params{
				HDBUserKey: "test-key",
				SID:        "1DB",
			},
			want: cmpopts.AnyError,
		},
		{
			name: "HDBUserstoreKeyInvalidSIDWhitespace",
			p: Params{
				HDBUserKey: "test-key",
				SID:        "HDB -c",
			},
			want: cmpopts.AnyError,
		},
		{
			name: "HDBUserstoreKeyNoKey",
			p: Params{
				SID: "TST",
			},
			want: cmpopts.AnyError,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, got := CreateDBHandle(context.Background(), test.p)
			if !cmp.Equal(got, test.want, cmpopts.EquateErrors()) {
				t.Errorf("CreateDBHandle()=%v, want=%v", got, test.want)
			}
		})
	}
}

func TestQueryValid(t *testing.T) {
	testCMDDBHandle, err := NewCMDDBHandle(Params{
		SID:        "TST",
		HDBUserKey: "testHDBUserKey",
	})
	if err != nil {
		t.Fatalf("NewCMDDBHandle() unexpected error: %v", err)
	}
	testQueryOut := `1,"test2"
3,"test4"
5,"test6"
`
	testResultRows := []string{
		`1,"test2"`,
		`3,"test4"`,
		`5,"test6"`,
	}
	testQuery := "TEST VALID 'QUERY'"
	fakeExec := func(ctx context.Context, cmdParams commandlineexecutor.Params) commandlineexecutor.Result {
		if cmdParams.Args[len(cmdParams.Args)-1] == testQuery {
			return commandlineexecutor.Result{
				StdOut:   testQueryOut,
				ExitCode: 0,
			}
		}
		return commandlineexecutor.Result{
			StdOut:   "incorrect result",
			ExitCode: 0,
		}
	}

	gotRes, gotErr := testCMDDBHandle.Query(context.Background(), testQuery, fakeExec)
	if gotErr != nil {
		t.Fatalf("Query(%s) returns error=%s, want error=nil", testQuery, gotErr)
	}
	if !cmp.Equal(gotRes.cmdDBResult, testResultRows) {
		t.Errorf("Query(%s).cmdDBResult=%v, want=%v", testQuery, gotRes.cmdDBResult, testResultRows)
	}
}

func TestQueryInvalid(t *testing.T) {
	testCMDDBHandle, err := NewCMDDBHandle(Params{
		SID:        "TST",
		HDBUserKey: "testHDBUserKey",
	})
	if err != nil {
		t.Fatalf("NewCMDDBHandle() unexpected error: %v", err)
	}

	testQuery := "TEST INVALID QUERY"
	fakeExec := func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
		return commandlineexecutor.Result{
			StdErr:   "test error",
			ExitCode: 3, // Exit code for invalid queries
		}
	}

	gotRes, gotErr := testCMDDBHandle.Query(context.Background(), testQuery, fakeExec)
	if gotRes != nil || gotErr == nil {
		t.Errorf("Query(%s)=(%#v, %v), want=(nil, any error)", testQuery, gotRes, gotErr)
	}
}

func TestReadRow(t *testing.T) {
	tests := []struct {
		name      string
		sqlResult []string
		wantDest  [][]any
		wantErr   []error
	}{
		{
			name: "ValidResult",
			sqlResult: []string{
				`1,"test 1",1.1,TRUE,"2000-01-23"`,
				`2,"test 2",1.2,FALSE,4`,
			},
			wantDest: [][]any{
				[]any{int64(1), "test 1", float64(1.1), true, "2000-01-23"},
				[]any{int64(2), "test 2", float64(1.2), false, "4"},
			},
			wantErr: []error{nil, nil},
		},
		{
			name: "ValidResultNullValues",
			sqlResult: []string{
				`1,"test1",1.1,TRUE,"2000-01-23"`,
				`2,?,1.2,TRUE,"2000-02-23"`,
				`?,"test3",1.3,FALSE,"2000-03-23"`,
				`4,"test4",?,TRUE,"2000-04-23"`,
				`5,"test5",1.5,?,"2000-05-23"`,
				`6,"test6",1.6,TRUE,?`,
			},
			wantDest: [][]any{
				[]any{int64(1), "test1", float64(1.1), true, "2000-01-23"},
				[]any{int64(2), "", float64(1.2), true, "2000-02-23"},
				[]any{int64(0), "test3", float64(1.3), false, "2000-03-23"},
				[]any{int64(4), "test4", float64(0.0), true, "2000-04-23"},
				[]any{int64(5), "test5", float64(1.5), false, "2000-05-23"},
				[]any{int64(6), "test6", float64(1.6), true, ""},
			},
			wantErr: []error{nil, nil, nil, nil, nil, nil, nil},
		},
		{
			name: "ValidResultWithDelimLiteral",
			sqlResult: []string{
				`1,"test,1",1.1,TRUE,"2000-01-23"`,
				`2,"test,2",1.2,FALSE,"2000-02-23"`,
			},
			wantDest: [][]any{
				[]any{int64(1), "test,1", float64(1.1), true, "2000-01-23"},
				[]any{int64(2), "test,2", float64(1.2), false, "2000-02-23"},
			},
			wantErr: []error{nil, nil},
		},
		{
			// hdbsql encloses string-typed columns in quotes even when their
			// content is numeric (e.g. M_INIFILE_CONTENTS.VALUE or LPAD output).
			name: "ValidResultQuotedPrimitives",
			sqlResult: []string{
				`"1048576","test1","0.28","TRUE","2000-01-23"`,
				`"  2","test2","   1.50","false",3`,
			},
			wantDest: [][]any{
				[]any{int64(1048576), "test1", float64(0.28), true, "2000-01-23"},
				[]any{int64(2), "test2", float64(1.5), false, "3"},
			},
			wantErr: []error{nil, nil},
		},
		{
			// Stripping quotes and whitespace from a primitive column must not make
			// invalid content parse successfully. Each row has exactly one invalid
			// quoted primitive; all other columns are valid.
			name: "InvalidResultQuotedPrimitives",
			sqlResult: []string{
				`"abc","test1",1.1,TRUE,"2000-01-23"`, // Column 1 is expected to be int64; "abc" is non-numeric.
				`"","test2",1.2,TRUE,"2000-02-23"`,    // Column 1 is expected to be int64; an empty string is an error, not NULL (0).
				`"   ","test3",1.3,TRUE,"2000-03-23"`, // Column 1 is expected to be int64; whitespace-only is an error, not NULL (0).
				`"1 0","test4",1.4,TRUE,"2000-04-23"`, // Column 1 is expected to be int64; inner space is not trimmed.
				`5,"test5","1.2.3",TRUE,"2000-05-23"`, // Column 3 is expected to be float64; "1.2.3" is malformed.
				`6,"test6",1.6,"maybe","2000-06-23"`,  // Column 4 is expected to be bool; "maybe" is non-boolean.
			},
			wantDest: [][]any{nil, nil, nil, nil, nil, nil},
			wantErr: []error{
				cmpopts.AnyError, cmpopts.AnyError, cmpopts.AnyError,
				cmpopts.AnyError, cmpopts.AnyError, cmpopts.AnyError,
			},
		},
		{
			name: "InvalidResultIncorrectColumnCount",
			sqlResult: []string{
				`1,"test1","2000-01-23"`,
				`2,"test2","2000-02-23"`,
			},
			wantDest: [][]any{nil, nil},
			wantErr:  []error{cmpopts.AnyError, cmpopts.AnyError},
		},
		{
			name: "InvalidResultInvalidColumnType",
			sqlResult: []string{
				`1,"test1","Incorrect type",TRUE,"2000-01-23"`,
				`3.4,"test2",1.2,FALSE,"2000-02-23"`,
			},
			wantDest: [][]any{nil, nil},
			wantErr:  []error{cmpopts.AnyError, cmpopts.AnyError},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			qr := QueryResults{
				useCMD:           true,
				cmdDBResult:      tc.sqlResult,
				cmdDBResultIndex: -1,
			}
			dest := []any{new(int64), new(string), new(float64), new(bool), new(any)}
			parsedResults := [][]any{}
			gotErrs := []error{}
			for qr.Next() {
				gotErr := qr.ReadRow(dest...)
				gotErrs = append(gotErrs, gotErr)
				values := valuesFromPointerArray(dest)
				parsedResults = append(parsedResults, values)
			}

			if len(parsedResults) != len(tc.wantDest) {
				t.Fatalf("ReadRow() read: %v rows, want: %v rows", len(parsedResults), len(tc.wantDest))
			}
			for i, result := range parsedResults {
				if !cmp.Equal(gotErrs[i], tc.wantErr[i], cmpopts.EquateErrors()) {
					t.Errorf("ReadRow() at index %d read error: %v, want: %v", i, gotErrs[i], tc.wantErr[i])
					continue
				}
				if gotErrs[i] != nil {
					// Behaviour for error case is undefined. Do not check parsed values
					continue
				}
				if !cmp.Equal(result, tc.wantDest[i]) {
					t.Errorf("ReadRow() at index %d read values: %v, want: %v", i, result, tc.wantDest[i])
				}
			}
		})
	}
}

func TestCreateDBHandleWithPing(t *testing.T) {
	type ContextKey string
	pingError := errors.New("ping error")
	const curCount ContextKey = "CurrentCount"
	alwaysFail := func(ctx context.Context, db *DBHandle) error {
		return pingError
	}
	alwaysPass := func(ctx context.Context, db *DBHandle) error {
		return nil
	}
	passAfterCount := func(count int) func(ctx context.Context, db *DBHandle) error {
		return func(ctx context.Context, db *DBHandle) error {
			curCount := ctx.Value(curCount).(int)
			if curCount >= count {
				return nil
			}
			return pingError
		}
	}
	allParams := map[string]Params{
		"GoHDB": Params{
			Username: "foo",
			Password: "bar",
			Host:     "localhost",
			Port:     "30015",
		},
		"CMDDB": Params{
			SID:        "TST",
			HDBUserKey: "testHDBUserKey",
		},
	}
	tests := []struct {
		name            string
		spec            *PingSpec
		wantedPingCalls int
		wantErr         error
	}{
		{
			name:            "NoCallsWhenNoPingSpec",
			spec:            nil,
			wantedPingCalls: 0,
			wantErr:         nil,
		},
		{
			name: "NoRetriesWhenPingSucceeds",
			spec: &PingSpec{
				MaxRetries: 1,
				pingImpl:   alwaysPass,
			},
			wantedPingCalls: 1,
			wantErr:         nil,
		},
		{
			name: "NoRetriesShouldCallPingOnce",
			spec: &PingSpec{
				MaxRetries: 0,
				pingImpl:   alwaysFail,
			},
			wantedPingCalls: 1,
			wantErr:         pingError,
		},
		{
			name: "NegativeMaxRetriesClampedToOne",
			spec: &PingSpec{
				MaxRetries: -1,
				pingImpl:   alwaysFail,
			},
			wantedPingCalls: 1,
			wantErr:         pingError,
		},
		{
			name: "AtMostMaxRetriesWhenPingFails",
			spec: &PingSpec{
				MaxRetries: 1,
				pingImpl:   passAfterCount(3),
			},
			wantedPingCalls: 2,
			wantErr:         pingError,
		},
		{
			name: "RetriesStopWhenPingSucceeds",
			spec: &PingSpec{
				MaxRetries: 1,
				pingImpl:   passAfterCount(2),
			},
			wantedPingCalls: 2,
			wantErr:         nil,
		},
	}
	for paramType, paramVal := range allParams {
		for _, tc := range tests {
			testName := fmt.Sprintf("%s%s", tc.name, paramType)
			t.Run(testName, func(t *testing.T) {
				testParams := paramVal
				numPingCalls := 0
				if tc.spec != nil {
					testParams.PingSpec = &PingSpec{
						MaxRetries: tc.spec.MaxRetries,
						pingImpl: func(ctx context.Context, db *DBHandle) error {
							numPingCalls++
							ctx = context.WithValue(ctx, curCount, numPingCalls)
							return tc.spec.pingImpl(ctx, db)
						},
					}
				}
				_, err := CreateDBHandle(context.Background(), testParams)
				if numPingCalls != tc.wantedPingCalls {
					t.Errorf("CreateDBHandle() ping invocations = %d, want %d", numPingCalls, tc.wantedPingCalls)
				}
				if !cmp.Equal(tc.wantErr, err, cmpopts.EquateErrors()) {
					t.Errorf("CreateDBHandle() error = %v, want %v", err, tc.wantErr)
				}
			})
		}
	}
}

type mockHdbError struct {
	mockString string
	mockInt    int
}

func (e *mockHdbError) Error() string   { return e.mockString }
func (e *mockHdbError) StmtNo() int     { return e.mockInt }
func (e *mockHdbError) Code() int       { return e.mockInt }
func (e *mockHdbError) Position() int   { return e.mockInt }
func (e *mockHdbError) Level() int      { return e.mockInt }
func (e *mockHdbError) Text() string    { return e.mockString }
func (e *mockHdbError) IsWarning() bool { return false }
func (e *mockHdbError) IsError() bool   { return true }
func (e *mockHdbError) IsFatal() bool   { return false }

func TestIsAuthError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "NilCase",
			err:  nil,
			want: false,
		},
		{
			name: "NonHdbError",
			err:  errors.New("non-hdb error"),
			want: false,
		},
		{
			name: "NonAuthHdbError",
			err:  &mockHdbError{mockString: "non-auth hdb error", mockInt: 1},
			want: false,
		},
		{
			name: "AuthHdbError",
			// This is a real error message as it appears in our logs.
			err:  &mockHdbError{mockString: "SQL Error 10 - authentication failed (statement no: 0)", mockInt: 10},
			want: true,
		},
		{
			name: "HDBSQLAuthError",
			err:  errors.New("command failed with exit code 10, stderr: * 10: authentication failed SQLSTATE: 28000"),
			want: true,
		},
		{
			name: "HDBSQLUserLocked332",
			err:  errors.New("command failed with exit code 332, stderr: * 332: user is locked; try again later SQLSTATE: 28000"),
			want: true,
		},
		{
			name: "HDBSQLForcedPasswordChange414",
			err:  errors.New("command failed with exit code 414, stderr: * 414: user is forced to change password SQLSTATE: 28000"),
			want: true,
		},
		{
			name: "HDBSQLUserDeactivated415",
			err:  errors.New("command failed with exit code 415, stderr: * 415: user is deactivated SQLSTATE: 28000"),
			want: true,
		},
		{
			name: "HDBSQLUserExpired416",
			err:  errors.New("command failed with exit code 416, stderr: * 416: user is not valid SQLSTATE: 28000"),
			want: true,
		},
		{
			name: "HDBSQLNonAuthError",
			err:  errors.New("command failed with exit code 1, stderr: * 2: general error: port 3320 unreachable"),
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := IsAuthError(tc.err)
			if got != tc.want {
				t.Errorf("isAuthError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestIsConnectionOrAuthError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "NilError",
			err:  nil,
			want: false,
		},
		{
			name: "AuthHDBError",
			err:  &mockHdbError{mockString: "SQL Error 10 - authentication failed", mockInt: 10},
			want: true,
		},
		{
			name: "HDBSQLAuthError",
			err:  errors.New("command failed with exit code 332, stderr: * 332: user is locked"),
			want: true,
		},
		{
			name: "NonAuthHDBQuerySQLError",
			err:  &mockHdbError{mockString: "SQL Error 258 - insufficient privilege", mockInt: 258},
			want: false,
		},
		{
			name: "ContextDeadlineExceeded",
			err:  fmt.Errorf("query timed out: %w", context.DeadlineExceeded),
			want: true,
		},
		{
			name: "IOEOF",
			err:  fmt.Errorf("stream closed: %w", io.EOF),
			want: true,
		},
		{
			name: "IOUnexpectedEOF",
			err:  fmt.Errorf("truncated: %w", io.ErrUnexpectedEOF),
			want: true,
		},
		{
			name: "SQLErrConnDone",
			err:  fmt.Errorf("pool closed: %w", sql.ErrConnDone),
			want: true,
		},
		{
			name: "DriverErrBadConn",
			err:  fmt.Errorf("driver error: %w", sqldriver.ErrBadConn),
			want: true,
		},
		{
			name: "NetError",
			err:  &net.DNSError{Err: "no such host", Name: "hana.local"},
			want: true,
		},
		{
			name: "HDBSQLCannotConnect",
			err:  errors.New("command failed with exit code 1, stderr: * -10709: Connection failed (RTE:[89006] System call 'connect' failed)"),
			want: true,
		},
		{
			name: "GenericQueryError",
			err:  errors.New("no columns specified"),
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsConnectionOrAuthError(tc.err); got != tc.want {
				t.Errorf("IsConnectionOrAuthError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestQueryExecutionError(t *testing.T) {
	testCMDDBHandle, err := NewCMDDBHandle(Params{
		SID:        "TST",
		HDBUserKey: "testHDBUserKey",
	})
	if err != nil {
		t.Fatalf("NewCMDDBHandle() unexpected error: %v", err)
	}

	testQuery := "TEST EXECUTION ERROR QUERY"
	expectedError := errors.New("execution failed")
	fakeExec := func(context.Context, commandlineexecutor.Params) commandlineexecutor.Result {
		return commandlineexecutor.Result{
			Error:  expectedError,
			StdErr: "some command error details",
		}
	}

	_, gotErr := testCMDDBHandle.Query(context.Background(), testQuery, fakeExec)
	if gotErr == nil {
		t.Fatalf("Query(%s) returned nil error, want error", testQuery)
	}
	if !errors.Is(gotErr, expectedError) {
		t.Errorf("Query(%s) error = %v, want to contain %v", testQuery, gotErr, expectedError)
	}
}

func TestDBHandleClose(t *testing.T) {
	goHDBHandle, err := NewGoDBHandle(t.Context(), Params{Password: "fakePass"})
	if err != nil {
		t.Fatalf("NewGoDBHandle() unexpected error: %v", err)
	}
	cmdHandle, err := NewCMDDBHandle(Params{SID: "TST", HDBUserKey: "testKey"})
	if err != nil {
		t.Fatalf("NewCMDDBHandle() unexpected error: %v", err)
	}

	tests := []struct {
		name   string
		handle *DBHandle
	}{
		{
			name:   "NilHandle",
			handle: nil,
		},
		{
			name:   "CMDHandle",
			handle: cmdHandle,
		},
		{
			name:   "GoHDBHandleNilDB",
			handle: &DBHandle{useCMD: false},
		},
		{
			name:   "GoHDBHandle",
			handle: goHDBHandle,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.handle.Close(); err != nil {
				t.Errorf("DBHandle.Close() = %v, want nil", err)
			}
		})
	}

	if err := goHDBHandle.Ping(t.Context()); err == nil {
		t.Errorf("goHDBHandle.Ping() after Close() = nil, want error")
	}
}

func TestQueryResultsClose(t *testing.T) {
	tests := []struct {
		name string
		qr   *QueryResults
	}{
		{
			name: "NilResults",
			qr:   nil,
		},
		{
			name: "CMDResults",
			qr:   &QueryResults{useCMD: true},
		},
		{
			name: "GoHDBResultsNilRows",
			qr:   &QueryResults{useCMD: false},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.qr.Close(); err != nil {
				t.Errorf("QueryResults.Close() = %v, want nil", err)
			}
		})
	}
}

func TestQueryResultsErr(t *testing.T) {
	tests := []struct {
		name string
		qr   *QueryResults
	}{
		{
			name: "NilResults",
			qr:   nil,
		},
		{
			name: "CMDResults",
			qr:   &QueryResults{useCMD: true},
		},
		{
			name: "GoHDBResultsNilRows",
			qr:   &QueryResults{useCMD: false},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.qr.Err(); err != nil {
				t.Errorf("QueryResults.Err() = %v, want nil", err)
			}
		})
	}
}

func TestBuildHDBDSNRoundTrip(t *testing.T) {
	const (
		specialUser = "user?param=1@evilhost"
		specialPass = "pass with spaces & % + ? @ #"
	)
	dsn, err := buildHDBDSN(Params{
		Host:     "localhost",
		Port:     "30015",
		Username: specialUser,
		Password: specialPass,
	})
	if err != nil {
		t.Fatalf("buildHDBDSN() unexpected error: %v", err)
	}

	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("url.Parse(%q) unexpected error: %v", dsn, err)
	}
	if parsed.Host != "localhost:30015" {
		t.Errorf("url.Parse(dsn).Host = %q, want %q", parsed.Host, "localhost:30015")
	}
	if len(parsed.Query()) != 0 {
		t.Errorf("url.Parse(dsn).Query() = %v, want empty query", parsed.Query())
	}
	if gotUser := parsed.User.Username(); gotUser != specialUser {
		t.Errorf("url.Parse(dsn).User.Username() = %q, want %q", gotUser, specialUser)
	}
	if gotPass, ok := parsed.User.Password(); !ok || gotPass != specialPass {
		t.Errorf("url.Parse(dsn).User.Password() = (%q, %v), want (%q, true)", gotPass, ok, specialPass)
	}
}

func TestNewGoDBHandleDSNSafetyAndValidation(t *testing.T) {
	invalidPEMPath := filepath.Join(t.TempDir(), "invalid.pem")
	if err := os.WriteFile(invalidPEMPath, []byte("not-a-valid-pem"), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", invalidPEMPath, err)
	}

	const specialPassword = "pass with spaces & % + ? @ #"

	tests := []struct {
		name    string
		params  Params
		wantErr bool
	}{
		{
			name: "SpecialCharsInUserAndPassword",
			params: Params{
				Host:     "localhost",
				Port:     "30015",
				Username: "user?param=1@evilhost",
				Password: specialPassword,
			},
			wantErr: false,
		},
		{
			name: "EnableSSLWithSystemRootCA",
			params: Params{
				Host:           "localhost",
				Port:           "30015",
				Username:       "test-user",
				Password:       specialPassword,
				EnableSSL:      true,
				HostNameInCert: "hana.example.com",
			},
			wantErr: false,
		},
		{
			name: "InvalidHostWithQueryDelimiter",
			params: Params{
				Host:     "localhost?timeout=1",
				Port:     "30015",
				Username: "test-user",
				Password: specialPassword,
			},
			wantErr: true,
		},
		{
			name: "InvalidPortZero",
			params: Params{
				Host:     "localhost",
				Port:     "0",
				Username: "test-user",
				Password: specialPassword,
			},
			wantErr: true,
		},
		{
			name: "InvalidPortOutOfRange",
			params: Params{
				Host:     "localhost",
				Port:     "65536",
				Username: "test-user",
				Password: specialPassword,
			},
			wantErr: true,
		},
		{
			name: "InvalidPortNonNumeric",
			params: Params{
				Host:     "localhost",
				Port:     "abc",
				Username: "test-user",
				Password: specialPassword,
			},
			wantErr: true,
		},
		{
			name: "MissingRootCAFile",
			params: Params{
				Host:           "localhost",
				Port:           "30015",
				Username:       "test-user",
				Password:       specialPassword,
				EnableSSL:      true,
				HostNameInCert: "hana.example.com",
				RootCAFile:     filepath.Join(t.TempDir(), "missing.pem"),
			},
			wantErr: true,
		},
		{
			name: "InvalidPEMRootCAFile",
			params: Params{
				Host:           "localhost",
				Port:           "30015",
				Username:       "test-user",
				Password:       specialPassword,
				EnableSSL:      true,
				HostNameInCert: "hana.example.com",
				RootCAFile:     invalidPEMPath,
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handle, err := NewGoDBHandle(t.Context(), tc.params)
			if (err != nil) != tc.wantErr {
				t.Fatalf("NewGoDBHandle(%s) err = %v, wantErr = %v", tc.name, err, tc.wantErr)
			}
			if err != nil {
				if strings.Contains(err.Error(), specialPassword) {
					t.Errorf("NewGoDBHandle(%s) error %q leaked password", tc.name, err.Error())
				}
				return
			}
			defer handle.Close()
		})
	}
}

func TestSanitizeDBOpenError(t *testing.T) {
	const (
		host       = "localhost"
		rawPass    = "pass with spaces@?%#"
		dataSource = "hdb://user:pass%20with%20spaces%40%3F%25%23@localhost:30015"
	)
	encodedPass := strings.TrimPrefix(url.UserPassword("", rawPass).String(), ":")
	innerErr := errors.New("invalid port")
	safeErr := errors.New("driver not registered")

	tests := []struct {
		name         string
		err          error
		wantWrapped  error
		wantRedacted bool
	}{
		{
			name:         "URLErrorStripsURLAndPreservesUnderlyingError",
			err:          &url.Error{Op: "parse", URL: dataSource, Err: innerErr},
			wantWrapped:  innerErr,
			wantRedacted: true,
		},
		{
			name:         "NonURLErrorContainingRawPassword",
			err:          fmt.Errorf("failed with password %s", rawPass),
			wantRedacted: true,
		},
		{
			name:         "NonURLErrorContainingEncodedPassword",
			err:          fmt.Errorf("failed with encoded password %s", encodedPass),
			wantRedacted: true,
		},
		{
			name:         "NonURLErrorContainingFullDSN",
			err:          fmt.Errorf("invalid dsn %s", dataSource),
			wantRedacted: true,
		},
		{
			name:         "SafeNonURLErrorReturnedUnchanged",
			err:          safeErr,
			wantWrapped:  safeErr,
			wantRedacted: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeDBOpenError(tc.err, host, rawPass, dataSource)
			if got == nil {
				t.Fatalf("sanitizeDBOpenError(%s) = nil, want non-nil error", tc.name)
			}
			if tc.wantWrapped != nil && !errors.Is(got, tc.wantWrapped) {
				t.Errorf("errors.Is(sanitizeDBOpenError(%s), %v) = false, want true (got %v)", tc.name, tc.wantWrapped, got)
			}
			if tc.wantRedacted {
				if strings.Contains(got.Error(), rawPass) || strings.Contains(got.Error(), encodedPass) || strings.Contains(got.Error(), dataSource) {
					t.Errorf("sanitizeDBOpenError(%s) = %q, leaked credentials", tc.name, got.Error())
				}
			}
		})
	}
}

func TestCreateDBHandlePingFailureClosesHandle(t *testing.T) {
	pingErr := errors.New("connection refused")
	var captured *DBHandle
	p := Params{
		Username: "foo",
		Password: "bar",
		Host:     "localhost",
		Port:     "30015",
		PingSpec: &PingSpec{
			MaxRetries: 0,
			pingImpl: func(ctx context.Context, db *DBHandle) error {
				captured = db
				return pingErr
			},
		},
	}

	got, err := CreateDBHandle(context.Background(), p)
	if !errors.Is(err, pingErr) {
		t.Fatalf("CreateDBHandle() err = %v, want %v", err, pingErr)
	}
	if got != nil {
		t.Fatalf("CreateDBHandle() handle = %v, want nil", got)
	}
	if captured == nil {
		t.Fatal("pingImpl was not invoked")
	}
	if pingAfterCloseErr := captured.Ping(context.Background()); pingAfterCloseErr == nil || !strings.Contains(pingAfterCloseErr.Error(), "database is closed") {
		t.Errorf("captured.Ping() after failed CreateDBHandle = %v, want database closed error (handle leaked)", pingAfterCloseErr)
	}
}

func TestCreateDBHandleStopsRetriesOnAuthError(t *testing.T) {
	authErr := &mockHdbError{mockString: "SQL Error 10 - authentication failed (statement no: 0)", mockInt: 10}
	var captured *DBHandle
	pingCalls := 0
	p := Params{
		Username: "foo",
		Password: "bar",
		Host:     "localhost",
		Port:     "30015",
		PingSpec: &PingSpec{
			MaxRetries: 3,
			Timeout:    5 * time.Second,
			pingImpl: func(ctx context.Context, db *DBHandle) error {
				pingCalls++
				captured = db
				return authErr
			},
		},
	}

	got, err := CreateDBHandle(context.Background(), p)
	if !errors.Is(err, authErr) {
		t.Fatalf("CreateDBHandle() err = %v, want %v", err, authErr)
	}
	if got != nil {
		t.Fatalf("CreateDBHandle() handle = %v, want nil", got)
	}
	if pingCalls != 1 {
		t.Errorf("CreateDBHandle() pingCalls = %d, want 1 (must not retry auth errors)", pingCalls)
	}
	if pingAfterCloseErr := captured.Ping(context.Background()); pingAfterCloseErr == nil || !strings.Contains(pingAfterCloseErr.Error(), "database is closed") {
		t.Errorf("captured.Ping() after auth failure = %v, want database closed error (handle leaked)", pingAfterCloseErr)
	}
}

func TestCreateDBHandlePerPingDeadlineAndCancel(t *testing.T) {
	t.Run("AppliesPerPingDeadline", func(t *testing.T) {
		var sawDeadline bool
		p := Params{
			Username: "foo",
			Password: "bar",
			Host:     "localhost",
			Port:     "30015",
			PingSpec: &PingSpec{
				MaxRetries: 0,
				Timeout:    2 * time.Second,
				pingImpl: func(ctx context.Context, db *DBHandle) error {
					_, sawDeadline = ctx.Deadline()
					return errors.New("transient ping failure")
				},
			},
		}

		start := time.Now()
		_, err := CreateDBHandle(context.Background(), p)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("CreateDBHandle() err = nil, want error")
		}
		if !sawDeadline {
			t.Error("pingImpl context had no deadline, want PingSpec.Timeout deadline")
		}
		if elapsed >= 1500*time.Millisecond {
			t.Errorf("CreateDBHandle() elapsed = %v, want no trailing sleep after final attempt", elapsed)
		}
	})

	t.Run("StopsOnContextCancelDuringRetryWait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var captured *DBHandle
		pingCalls := 0
		p := Params{
			Username: "foo",
			Password: "bar",
			Host:     "localhost",
			Port:     "30015",
			PingSpec: &PingSpec{
				MaxRetries: 3,
				Timeout:    5 * time.Second,
				pingImpl: func(pingCtx context.Context, db *DBHandle) error {
					pingCalls++
					captured = db
					cancel()
					return errors.New("temporary failure")
				},
			},
		}

		_, err := CreateDBHandle(ctx, p)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CreateDBHandle() err = %v, want %v", err, context.Canceled)
		}
		if pingCalls != 1 {
			t.Errorf("CreateDBHandle() pingCalls = %d, want 1", pingCalls)
		}
		if pingAfterCloseErr := captured.Ping(context.Background()); pingAfterCloseErr == nil || !strings.Contains(pingAfterCloseErr.Error(), "database is closed") {
			t.Errorf("captured.Ping() after canceled CreateDBHandle = %v, want database closed error", pingAfterCloseErr)
		}
	})
}

func TestNewGoDBHandlePoolLimits(t *testing.T) {
	db, err := NewGoDBHandle(context.Background(), Params{
		Username:        "foo",
		Password:        "bar",
		Host:            "localhost",
		Port:            "30015",
		MaxOpenConns:    1,
		MaxIdleConns:    -1,
		ConnMaxIdleTime: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewGoDBHandle() unexpected error: %v", err)
	}
	defer db.Close()

	if got := db.goHDBHandle.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("db.goHDBHandle.Stats().MaxOpenConnections = %d, want 1", got)
	}
}

type fakePoolLimiter struct {
	openCalled     bool
	openVal        int
	idleCalled     bool
	idleVal        int
	idleTimeCalled bool
	idleTimeVal    time.Duration
}

func (f *fakePoolLimiter) SetMaxOpenConns(n int) {
	f.openCalled = true
	f.openVal = n
}

func (f *fakePoolLimiter) SetMaxIdleConns(n int) {
	f.idleCalled = true
	f.idleVal = n
}

func (f *fakePoolLimiter) SetConnMaxIdleTime(d time.Duration) {
	f.idleTimeCalled = true
	f.idleTimeVal = d
}

func TestApplyPoolLimits(t *testing.T) {
	t.Run("AppliesNonZeroLimits", func(t *testing.T) {
		f := &fakePoolLimiter{}
		applyPoolLimits(f, Params{
			MaxOpenConns:    2,
			MaxIdleConns:    -1,
			ConnMaxIdleTime: 30 * time.Second,
		})
		if !f.openCalled || f.openVal != 2 {
			t.Errorf("SetMaxOpenConns = (called=%v, val=%d), want (true, 2)", f.openCalled, f.openVal)
		}
		if !f.idleCalled || f.idleVal != -1 {
			t.Errorf("SetMaxIdleConns = (called=%v, val=%d), want (true, -1)", f.idleCalled, f.idleVal)
		}
		if !f.idleTimeCalled || f.idleTimeVal != 30*time.Second {
			t.Errorf("SetConnMaxIdleTime = (called=%v, val=%v), want (true, 30s)", f.idleTimeCalled, f.idleTimeVal)
		}
	})

	t.Run("SkipsZeroLimits", func(t *testing.T) {
		f := &fakePoolLimiter{}
		applyPoolLimits(f, Params{})
		if f.openCalled || f.idleCalled || f.idleTimeCalled {
			t.Errorf("applyPoolLimits(zero) called setters: open=%v idle=%v idleTime=%v, want all false", f.openCalled, f.idleCalled, f.idleTimeCalled)
		}
	})
}
