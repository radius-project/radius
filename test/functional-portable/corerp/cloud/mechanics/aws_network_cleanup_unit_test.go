/*
Copyright 2026 The Radius Authors.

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

package mechanics_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/docdb"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

type describeTestVPCFunc func(context.Context, *ec2.DescribeVpcsInput) (*ec2.DescribeVpcsOutput, error)

func (f describeTestVPCFunc) DescribeVpcs(ctx context.Context, input *ec2.DescribeVpcsInput, _ ...func(*ec2.Options)) (*ec2.DescribeVpcsOutput, error) {
	return f(ctx, input)
}

func TestAWSNetworkWaitForVPC(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		code  string
		calls int
	}{
		{name: "not found then available", code: "InvalidVpcID.NotFound", calls: 2},
		{name: "other EC2 error", code: "UnauthorizedOperation", calls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			apiErr := &smithy.GenericAPIError{Code: tt.code}
			client := describeTestVPCFunc(func(_ context.Context, input *ec2.DescribeVpcsInput) (*ec2.DescribeVpcsOutput, error) {
				calls++
				require.Equal(t, []string{"vpc-test"}, input.VpcIds)
				if calls == 1 {
					return nil, apiErr
				}
				return &ec2.DescribeVpcsOutput{Vpcs: []ec2types.Vpc{{State: ec2types.VpcStateAvailable}}}, nil
			})
			err := waitForTestVPC(t.Context(), client, "vpc-test")
			if tt.calls == 1 {
				require.ErrorIs(t, err, apiErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.calls, calls)
		})
	}
}

func testOwnedNetwork(t *testing.T) (testNetwork, []ec2types.Tag) {
	t.Helper()
	t.Setenv("GITHUB_REPOSITORY", "radius-project/radius")
	t.Setenv("GITHUB_RUN_ID", "123")
	t.Setenv("GITHUB_RUN_ATTEMPT", "2")
	tags, err := testNetworkTags("radiusfunctionaltest-owned", "1700000000", "docdb")
	require.NoError(t, err)
	n, err := ownedTestNetwork(ec2types.Vpc{VpcId: aws.String("vpc-owned"), Tags: tags}, "radius-project/radius")
	require.NoError(t, err)
	return n, tags
}

func TestAWSNetworkOwnership(t *testing.T) {
	n, tags := testOwnedNetwork(t)
	for _, key := range []string{"Name", "RadiusCreationTimestamp", networkRepositoryTag, networkRunTag, networkAttemptTag, networkKindTag} {
		t.Run("missing "+key, func(t *testing.T) {
			filtered := slices.DeleteFunc(slices.Clone(tags), func(tag ec2types.Tag) bool { return aws.ToString(tag.Key) == key })
			_, err := ownedTestNetwork(ec2types.Vpc{VpcId: aws.String(n.id), Tags: filtered}, n.repository)
			require.Error(t, err)
		})
	}
	_, err := ownedTestNetwork(ec2types.Vpc{VpcId: aws.String(n.id), Tags: tags}, "another/repository")
	require.Error(t, err)
	require.True(t, n.selected("", ""))
	require.True(t, n.selected("123", "2"))
	require.False(t, n.selected("123", "1"))
	require.False(t, n.selected("456", "2"))

	t.Setenv("GITHUB_RUN_ATTEMPT", "")
	_, err = testNetworkTags(n.name, n.timestamp, n.kind)
	require.Error(t, err)
	t.Setenv("GITHUB_REPOSITORY", "")
	t.Setenv("GITHUB_RUN_ID", "")
	localTags, err := testNetworkTags(n.name, n.timestamp, n.kind)
	require.NoError(t, err)
	_, err = ownedTestNetwork(ec2types.Vpc{VpcId: aws.String(n.id), Tags: localTags}, n.repository)
	require.Error(t, err, "scheduled cleanup must not claim local fixtures")
}

func TestAWSNetworkRunCompleted(t *testing.T) {
	n, _ := testOwnedNetwork(t)
	for _, tt := range []struct {
		name, body string
		status     int
		completed  bool
		wantError  bool
	}{
		{"completed", `{"id":123,"run_attempt":2,"status":"completed"}`, 200, true, false},
		{"running", `{"id":123,"run_attempt":2,"status":"in_progress"}`, 200, false, false},
		{"waiting", `{"id":123,"run_attempt":2,"status":"waiting"}`, 200, false, false},
		{"different attempt", `{"id":123,"run_attempt":3,"status":"completed"}`, 200, false, true},
		{"different run", `{"id":456,"run_attempt":2,"status":"completed"}`, 200, false, true},
		{"invalid status", `{"id":123,"run_attempt":2}`, 200, false, true},
		{"malformed", `{`, 200, false, true},
		{"denied", `{}`, 403, false, true},
		{"unknown run", `{}`, 404, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/repos/radius-project/radius/actions/runs/123/attempts/2", r.URL.Path)
				w.WriteHeader(tt.status)
				_, err := fmt.Fprint(w, tt.body)
				assert.NoError(t, err)
			}))
			defer server.Close()
			completed, err := networkRunCompleted(t.Context(), server.Client(), server.URL, "test-token", n)
			require.Equal(t, tt.completed, completed)
			if tt.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// A child test process lets the parent check cleanup after Fatal without failing itself.
func TestAWSNetworkRecoveryProcess(t *testing.T) {
	endpoint := os.Getenv("AWS_NETWORK_MOCK_ENDPOINT")
	if endpoint == "" {
		t.Skip("only used by TestAWSNetworkRecovery")
	}
	n := testNetwork{
		id: "vpc-owned", name: "radiusfunctionaltest-owned", timestamp: "1700000000",
		repository: "radius-project/radius", runID: "123", attempt: "2", kind: "docdb",
	}
	if strings.HasPrefix(os.Getenv("AWS_NETWORK_MOCK_CASE"), "msk-") {
		n.kind = "msk"
	}
	cfg := aws.Config{
		Region: "us-west-2", Credentials: aws.AnonymousCredentials{},
		BaseEndpoint: aws.String(endpoint), RetryMaxAttempts: 1,
	}
	recoverTestNetwork(t, cfg, n)
	if strings.HasSuffix(os.Getenv("AWS_NETWORK_MOCK_CASE"), "failed-test") {
		t.Fatal("injected test failure after cleanup registration")
	}
}

func TestAWSNetworkRecovery(t *testing.T) {
	_, tags := testOwnedNetwork(t)
	for _, scenario := range []string{
		"failed-test", "partial-setup", "already-deleted", "foreign-subnet", "foreign-subnet-group", "discovery-error",
		"msk-failed-test", "msk-partial-setup", "msk-foreign-cluster", "msk-foreign-network",
	} {
		t.Run(scenario, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			var clusterLists int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.NoError(t, r.ParseForm())
				action := r.Form.Get("Action")
				if r.URL.Path == "/api/v2/clusters" {
					action = "ListClustersV2"
				} else if strings.HasPrefix(r.URL.Path, "/api/v2/clusters/") {
					action = "DescribeClusterV2"
				}
				mu.Lock()
				calls = append(calls, action)
				if action == "ListClustersV2" {
					clusterLists++
				}
				lists := clusterLists
				mu.Unlock()
				w.Header().Set("Content-Type", "text/xml")
				switch action {
				case "ListClustersV2":
					w.Header().Set("Content-Type", "application/json")
					if scenario == "msk-partial-setup" || lists > 1 {
						fmt.Fprint(w, `{"clusterInfoList":[]}`)
					} else {
						fmt.Fprint(w, `{"clusterInfoList":[{"clusterName":"radiusfunctionaltest-owned","clusterArn":"arn:aws:kafka:us-west-2:123456789012:cluster/radiusfunctionaltest-owned/id"}]}`)
					}
				case "DescribeClusterV2":
					w.Header().Set("Content-Type", "application/json")
					timestamp, subnet := "1700000000", "subnet-owned"
					if scenario == "msk-foreign-cluster" {
						timestamp = "1800000000"
					}
					if scenario == "msk-foreign-network" {
						subnet = "subnet-another-test"
					}
					fmt.Fprintf(w, `{"clusterInfo":{"clusterName":"radiusfunctionaltest-owned","tags":{"RadiusCreationTimestamp":"%s"},"serverless":{"vpcConfigs":[{"subnetIds":["%s"]}]}}}`, timestamp, subnet)
				case "DescribeSubnets":
					if scenario == "discovery-error" {
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, `<Response><Errors><Error><Code>UnauthorizedOperation</Code><Message>denied</Message></Error></Errors></Response>`)
						return
					}
					fmt.Fprint(w, `<DescribeSubnetsResponse><subnetSet>`)
					if !strings.HasSuffix(scenario, "partial-setup") && scenario != "already-deleted" {
						fmt.Fprint(w, `<item><subnetId>subnet-owned</subnetId><vpcId>vpc-owned</vpcId><tagSet>`)
						for _, tag := range tags {
							value := aws.ToString(tag.Value)
							if strings.HasPrefix(scenario, "msk-") && aws.ToString(tag.Key) == networkKindTag {
								value = "msk"
							}
							if scenario == "foreign-subnet" && aws.ToString(tag.Key) == networkRunTag {
								value = "456"
							}
							fmt.Fprintf(w, "<item><key>%s</key><value>%s</value></item>", aws.ToString(tag.Key), value)
						}
						fmt.Fprint(w, `</tagSet></item>`)
					}
					fmt.Fprint(w, `</subnetSet></DescribeSubnetsResponse>`)
				case "DescribeDBClusters":
					fmt.Fprint(w, `<DescribeDBClustersResponse><DescribeDBClustersResult><DBClusters/></DescribeDBClustersResult></DescribeDBClustersResponse>`)
				case "DescribeDBSubnetGroups":
					if scenario == "partial-setup" || scenario == "already-deleted" {
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, `<ErrorResponse><Error><Code>DBSubnetGroupNotFoundFault</Code><Message>gone</Message></Error></ErrorResponse>`)
					} else {
						fmt.Fprint(w, `<DescribeDBSubnetGroupsResponse><DescribeDBSubnetGroupsResult><DBSubnetGroups><DBSubnetGroup><DBSubnetGroupName>radiusfunctionaltest-owned</DBSubnetGroupName><DBSubnetGroupArn>arn:aws:rds:us-west-2:123456789012:subgrp:radiusfunctionaltest-owned</DBSubnetGroupArn><VpcId>vpc-owned</VpcId></DBSubnetGroup></DBSubnetGroups></DescribeDBSubnetGroupsResult></DescribeDBSubnetGroupsResponse>`)
					}
				case "ListTagsForResource":
					timestamp := "1700000000"
					if scenario == "foreign-subnet-group" {
						timestamp = "1800000000"
					}
					fmt.Fprintf(w, `<ListTagsForResourceResponse><ListTagsForResourceResult><TagList><Tag><Key>RadiusCreationTimestamp</Key><Value>%s</Value></Tag></TagList></ListTagsForResourceResult></ListTagsForResourceResponse>`, timestamp)
				case "DescribeDBClusterSnapshots":
					fmt.Fprint(w, `<DescribeDBClusterSnapshotsResponse><DescribeDBClusterSnapshotsResult><DBClusterSnapshots/></DescribeDBClusterSnapshotsResult></DescribeDBClusterSnapshotsResponse>`)
				case "DeleteDBSubnetGroup":
					assert.Equal(t, "radiusfunctionaltest-owned", r.Form.Get("DBSubnetGroupName"))
					fmt.Fprint(w, `<DeleteDBSubnetGroupResponse/>`)
				case "DeleteSubnet":
					assert.Equal(t, "subnet-owned", r.Form.Get("SubnetId"))
					fmt.Fprint(w, `<DeleteSubnetResponse><return>true</return></DeleteSubnetResponse>`)
				case "DeleteVpc":
					assert.Equal(t, "vpc-owned", r.Form.Get("VpcId"))
					if scenario == "already-deleted" {
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, `<Response><Errors><Error><Code>InvalidVpcID.NotFound</Code><Message>gone</Message></Error></Errors></Response>`)
					} else {
						fmt.Fprint(w, `<DeleteVpcResponse><return>true</return></DeleteVpcResponse>`)
					}
				case "DescribeVpcs":
					assert.Equal(t, "vpc-owned", r.Form.Get("VpcId.1"))
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `<Response><Errors><Error><Code>InvalidVpcID.NotFound</Code><Message>gone</Message></Error></Errors></Response>`)
				default:
					t.Errorf("unexpected AWS action %q", action)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAWSNetworkRecoveryProcess$", "-test.v")
			command.Env = append(os.Environ(), "AWS_NETWORK_MOCK_ENDPOINT="+server.URL, "AWS_NETWORK_MOCK_CASE="+scenario)
			output, err := command.CombinedOutput()
			if strings.Contains(scenario, "failed-test") || strings.Contains(scenario, "foreign-") || scenario == "discovery-error" {
				require.Error(t, err, "%s", output)
			} else {
				require.NoError(t, err, "%s", output)
			}
			mu.Lock()
			recorded := slices.Clone(calls)
			listCount := clusterLists
			mu.Unlock()
			var deletes []string
			for _, action := range recorded {
				if strings.HasPrefix(action, "Delete") {
					deletes = append(deletes, action)
				}
			}
			switch scenario {
			case "foreign-subnet":
				require.Contains(t, string(output), "refusing unowned subnet")
				require.Empty(t, deletes, "%s", output)
			case "foreign-subnet-group":
				require.Contains(t, string(output), "refusing unowned DocumentDB resource")
				require.Empty(t, deletes, "%s", output)
			case "discovery-error":
				require.Contains(t, string(output), "UnauthorizedOperation")
				require.Empty(t, deletes, "%s", output)
			case "msk-foreign-cluster":
				require.Contains(t, string(output), "refusing unowned MSK cluster")
				require.Empty(t, deletes, "%s", output)
			case "msk-foreign-network":
				require.Contains(t, string(output), "refusing an MSK cluster outside VPC")
				require.Empty(t, deletes, "%s", output)
			case "msk-failed-test":
				require.Contains(t, string(output), "injected test failure")
				require.Equal(t, []string{"DeleteSubnet", "DeleteVpc"}, deletes, "%s", output)
				require.Equal(t, 2, listCount)
				require.Equal(t, "DescribeVpcs", recorded[len(recorded)-1])
			case "msk-partial-setup":
				require.Equal(t, []string{"DeleteVpc"}, deletes, "%s", output)
				require.Equal(t, "DescribeVpcs", recorded[len(recorded)-1])
			case "partial-setup", "already-deleted":
				require.Equal(t, []string{"DeleteDBSubnetGroup", "DeleteVpc"}, deletes, "%s", output)
				require.Equal(t, "DescribeVpcs", recorded[len(recorded)-1])
			default:
				require.Contains(t, string(output), "injected test failure")
				require.Equal(t, []string{"DeleteDBSubnetGroup", "DeleteSubnet", "DeleteVpc"}, deletes, "%s", output)
				require.Equal(t, "DescribeVpcs", recorded[len(recorded)-1])
			}
		})
	}
}

func TestAWSNetworkCleanupEntryPoint(t *testing.T) {
	for _, mode := range []string{"run", "stale"} {
		t.Run(mode, func(t *testing.T) {
			_, tags := testOwnedNetwork(t)
			var mu sync.Mutex
			deleted, checked := map[string]bool{}, map[string]bool{}
			listPages := 0
			awsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.NoError(t, r.ParseForm())
				w.Header().Set("Content-Type", "text/xml")
				switch action := r.Form.Get("Action"); action {
				case "DescribeVpcs":
					if id := r.Form.Get("VpcId.1"); id != "" {
						mu.Lock()
						gone := deleted[id]
						mu.Unlock()
						assert.True(t, gone, "checked disappearance before deletion")
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, `<Response><Errors><Error><Code>InvalidVpcID.NotFound</Code><Message>gone</Message></Error></Errors></Response>`)
						return
					}
					mu.Lock()
					listPages++
					mu.Unlock()
					assert.Equal(t, "tag:"+networkRepositoryTag, r.Form.Get("Filter.1.Name"))
					assert.Equal(t, "radius-project/radius", r.Form.Get("Filter.1.Value.1"))
					ids := []string{"123", "456"}
					next := "<nextToken>page-two</nextToken>"
					if r.Form.Get("NextToken") != "" {
						assert.Equal(t, "page-two", r.Form.Get("NextToken"))
						ids, next = []string{"789"}, ""
					}
					fmt.Fprint(w, `<DescribeVpcsResponse><vpcSet>`)
					for _, id := range ids {
						fmt.Fprintf(w, "<item><vpcId>vpc-%s</vpcId><tagSet>", id)
						for _, tag := range tags {
							value := aws.ToString(tag.Value)
							switch aws.ToString(tag.Key) {
							case "Name":
								value = "radiusfunctionaltest-" + id
							case networkRunTag:
								value = id
							case "RadiusCreationTimestamp":
								value = fmt.Sprint(time.Now().Unix())
							}
							fmt.Fprintf(w, "<item><key>%s</key><value>%s</value></item>", aws.ToString(tag.Key), value)
						}
						fmt.Fprint(w, `</tagSet></item>`)
					}
					fmt.Fprintf(w, "</vpcSet>%s</DescribeVpcsResponse>", next)
				case "DescribeSubnets":
					fmt.Fprint(w, `<DescribeSubnetsResponse><subnetSet/></DescribeSubnetsResponse>`)
				case "DescribeDBClusters":
					fmt.Fprint(w, `<DescribeDBClustersResponse><DescribeDBClustersResult><DBClusters/></DescribeDBClustersResult></DescribeDBClustersResponse>`)
				case "DescribeDBClusterSnapshots":
					fmt.Fprint(w, `<DescribeDBClusterSnapshotsResponse><DescribeDBClusterSnapshotsResult><DBClusterSnapshots/></DescribeDBClusterSnapshotsResult></DescribeDBClusterSnapshotsResponse>`)
				case "DescribeDBSubnetGroups", "DeleteDBSubnetGroup":
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `<ErrorResponse><Error><Code>DBSubnetGroupNotFoundFault</Code><Message>gone</Message></Error></ErrorResponse>`)
				case "DeleteVpc":
					id := r.Form.Get("VpcId")
					mu.Lock()
					deleted[id] = true
					mu.Unlock()
					fmt.Fprint(w, `<DeleteVpcResponse><return>true</return></DeleteVpcResponse>`)
				default:
					t.Errorf("unexpected AWS action %q", action)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer awsServer.Close()
			githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer fake-token", r.Header.Get("Authorization"))
				id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/radius-project/radius/actions/runs/"), "/attempts/2")
				assert.Contains(t, []string{"123", "456", "789"}, id)
				mu.Lock()
				checked[id] = true
				mu.Unlock()
				status := "completed"
				if id == "456" {
					status = "in_progress"
				}
				fmt.Fprintf(w, `{"id":%s,"run_attempt":2,"status":%q}`, id, status)
			}))
			defer githubServer.Close()
			for key, value := range map[string]string{
				"AWS_ENDPOINT_URL": awsServer.URL, "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS": "false",
				"AWS_ACCESS_KEY_ID": "fake-key", "AWS_SECRET_ACCESS_KEY": "fake-secret", "AWS_SESSION_TOKEN": "",
				"AWS_REGION": "us-west-2", "AWS_PROFILE": "", "AWS_EC2_METADATA_DISABLED": "true",
				"AWS_CONFIG_FILE": filepath.Join(t.TempDir(), "config"),
				"GITHUB_API_URL":  githubServer.URL, "GITHUB_TOKEN": "fake-token",
				"CLEANUP_RUN_ID": "123", "CLEANUP_RUN_ATTEMPT": "2",
			} {
				t.Setenv(key, value)
			}
			command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^Test_AWSCleanupNetworks$", "-test.timeout=45s", "-test.v")
			command.Env = append(os.Environ(), "RADIUS_TEST_AWS_NETWORK_CLEANUP="+mode)
			output, err := command.CombinedOutput()
			require.NoError(t, err, "%s", output)
			require.NotContains(t, string(output), "--- SKIP")
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, 2, listPages)
			if mode == "run" {
				require.Equal(t, map[string]bool{"vpc-123": true}, deleted)
				require.Equal(t, map[string]bool{"123": true}, checked)
			} else {
				require.Equal(t, map[string]bool{"vpc-123": true, "vpc-789": true}, deleted)
				require.Equal(t, map[string]bool{"123": true, "456": true, "789": true}, checked)
				require.Contains(t, string(output), "is still active")
			}
		})
	}
}

func TestAWSNetworkCleanupWorkflow(t *testing.T) {
	path := filepath.Join("..", "..", "..", "..", "..", ".github", "workflows", "cleanup-aws-test-networks.yaml")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var workflow struct {
		Concurrency struct {
			Group            string `yaml:"group"`
			CancelInProgress bool   `yaml:"cancel-in-progress"`
			Queue            string `yaml:"queue"`
		} `yaml:"concurrency"`
		On struct {
			WorkflowRun struct {
				Workflows []string `yaml:"workflows"`
				Types     []string `yaml:"types"`
			} `yaml:"workflow_run"`
			Schedule []map[string]string `yaml:"schedule"`
		} `yaml:"on"`
		Jobs map[string]struct {
			If          string            `yaml:"if"`
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				Uses string            `yaml:"uses"`
				Run  string            `yaml:"run"`
				If   string            `yaml:"if"`
				With map[string]any    `yaml:"with"`
				Env  map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(data, &workflow))
	require.Equal(t, "cleanup-aws-test-networks", workflow.Concurrency.Group)
	require.False(t, workflow.Concurrency.CancelInProgress)
	require.Equal(t, "max", workflow.Concurrency.Queue)
	require.Equal(t, []string{"Functional Tests (with Cloud Resources)"}, workflow.On.WorkflowRun.Workflows)
	require.Equal(t, []string{"completed"}, workflow.On.WorkflowRun.Types)
	require.NotEmpty(t, workflow.On.Schedule)
	job := workflow.Jobs["cleanup"]
	require.Equal(t, "github.repository == 'radius-project/radius'", job.If)
	require.Equal(t, "read", job.Permissions["actions"])
	require.Equal(t, "write", job.Permissions["issues"])
	var checkouts, invocations, reports int
	for _, step := range job.Steps {
		require.NotContains(t, step.Uses, "download-artifact")
		if strings.HasPrefix(step.Uses, "actions/checkout@") {
			checkouts++
			require.Equal(t, "refs/heads/main", step.With["ref"])
			require.Equal(t, false, step.With["persist-credentials"])
		}
		if step.Run != "" {
			invocations++
			require.Contains(t, step.Run, "-run '^Test_AWSCleanupNetworks$'")
			require.Contains(t, step.Run, "-count=1")
			require.Contains(t, step.Env["RADIUS_TEST_AWS_NETWORK_CLEANUP"], "github.event_name == 'workflow_run'")
			require.Equal(t, "${{ github.event.workflow_run.id }}", step.Env["CLEANUP_RUN_ID"])
			require.Equal(t, "${{ github.event.workflow_run.run_attempt }}", step.Env["CLEANUP_RUN_ATTEMPT"])
		}
		if strings.HasPrefix(step.Uses, "actions/github-script@") {
			reports++
			require.Equal(t, "failure()", step.If)
			require.Contains(t, step.With["script"], "report-aws-network-cleanup-failure.mjs")
		}
	}
	require.Equal(t, 1, checkouts)
	require.Equal(t, 1, invocations)
	require.Equal(t, 1, reports)
}

type networkRecoveryTransport func(*http.Request) (*http.Response, error)

func (f networkRecoveryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestAWSNetworkStatefulRecovery(t *testing.T) {
	for _, scenario := range []string{
		"docdb-owned", "docdb-foreign-cluster", "docdb-delete-denied", "docdb-snapshot-denied", "docdb-local-snapshot-denied",
		"docdb-snapshot-query-denied", "docdb-failed-owned", "docdb-incompatible-network-owned", "docdb-incompatible-restore-owned",
		"msk-owned", "msk-delete-denied",
	} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAWSNetworkStatefulRecoveryProcess$", "-test.timeout=3m", "-test.v")
			command.Env = append(os.Environ(), "AWS_NETWORK_STATEFUL_CASE="+scenario)
			output, err := command.CombinedOutput()
			if strings.HasSuffix(scenario, "owned") {
				require.NoError(t, err, "%s", output)
				require.Contains(t, string(output), "confirmed stateful recovery")
			} else {
				require.Error(t, err, "%s", output)
				if scenario == "docdb-foreign-cluster" {
					require.Contains(t, string(output), "refusing unowned DocumentDB resource")
				} else if strings.HasSuffix(scenario, "snapshot-denied") {
					require.Contains(t, string(output), "failed to delete the final snapshots of DocumentDB cluster")
				} else {
					require.Contains(t, string(output), "AccessDenied")
				}
				require.Contains(t, string(output), "confirmed retained dependencies")
			}
		})
	}
}

func TestAWSNetworkStatefulRecoveryProcess(t *testing.T) {
	scenario := os.Getenv("AWS_NETWORK_STATEFUL_CASE")
	if scenario == "" {
		t.Skip("only used by TestAWSNetworkStatefulRecovery")
	}
	n := testNetwork{
		id: "vpc-owned", name: "radiusfunctionaltest-owned", timestamp: "1700000000",
		repository: "radius-project/radius", runID: "123", attempt: "2", kind: "docdb",
	}
	if strings.HasPrefix(scenario, "msk-") {
		n.kind = "msk"
	}
	cluster, snapshot, subnetGroup, subnet, vpc := true, n.kind == "docdb", n.kind == "docdb", true, true
	clusterDeleting, snapshotDeleting, vpcDeleting := false, false, false
	clusterPolls, snapshotPolls, clusterDeletes, snapshotDeletes := 0, 0, 0, 0
	networkDeletes, vpcPolls := 0, 0
	start := time.Now()
	t.Cleanup(func() {
		if strings.HasSuffix(scenario, "owned") {
			require.False(t, cluster || snapshot || subnetGroup || subnet || vpc, "resources remain")
			require.GreaterOrEqual(t, clusterDeletes, 2, "transient delete rejection was not retried")
			require.GreaterOrEqual(t, clusterPolls, 2, "cluster disappearance was not checked")
			require.GreaterOrEqual(t, vpcPolls, 2, "VPC disappearance was not checked")
			require.GreaterOrEqual(t, time.Since(start), 45*time.Second, "delayed states were not polled")
			if n.kind == "docdb" {
				require.Equal(t, 1, snapshotDeletes)
				require.GreaterOrEqual(t, snapshotPolls, 2)
			}
			t.Log("confirmed stateful recovery")
		} else {
			require.True(t, subnet && vpc, "removed network with a retained dependency")
			if scenario == "docdb-foreign-cluster" {
				require.Zero(t, clusterDeletes)
				require.Zero(t, networkDeletes, "ownership failure attempted deletion")
			} else if strings.Contains(scenario, "snapshot") {
				require.False(t, cluster)
				require.True(t, snapshot)
				if scenario == "docdb-snapshot-query-denied" {
					require.Zero(t, snapshotDeletes)
				} else {
					require.Equal(t, 1, snapshotDeletes)
				}
				require.True(t, subnetGroup)
				require.Zero(t, networkDeletes, "snapshot cleanup failure attempted network deletion")
			} else {
				require.True(t, cluster)
				require.Equal(t, 1, clusterDeletes)
				require.Zero(t, snapshotDeletes)
			}
			t.Log("confirmed retained dependencies")
		}
	})
	cfg := aws.Config{
		Region: "us-west-2", Credentials: aws.AnonymousCredentials{}, RetryMaxAttempts: 1,
		HTTPClient: &http.Client{Transport: networkRecoveryTransport(func(r *http.Request) (*http.Response, error) {
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			require.NoError(t, r.ParseForm())
			action := r.Form.Get("Action")
			switch {
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/clusters/"):
				action = "DeleteCluster"
			case r.URL.Path == "/api/v2/clusters":
				action = "ListClustersV2"
			case strings.HasPrefix(r.URL.Path, "/api/v2/clusters/"):
				action = "DescribeClusterV2"
			}
			status, body, contentType := http.StatusOK, "", "text/xml"
			fail := func(code string) {
				status = http.StatusBadRequest
				if n.kind == "msk" && action == "DeleteCluster" {
					contentType = "application/json"
					body = fmt.Sprintf(`{"__type":%q,"message":%q}`, code, code)
				} else if action == "DeleteSubnet" || action == "DeleteVpc" || action == "DescribeVpcs" {
					body = fmt.Sprintf(`<Response><Errors><Error><Code>%s</Code><Message>%s</Message></Error></Errors></Response>`, code, code)
				} else {
					body = fmt.Sprintf(`<ErrorResponse><Error><Code>%s</Code><Message>%s</Message></Error></ErrorResponse>`, code, code)
				}
			}
			pollCluster := func() {
				if clusterDeleting {
					clusterPolls++
					if clusterPolls >= 2 {
						cluster = false
					}
				}
			}
			switch action {
			case "CreateVpc":
				body = `<CreateVpcResponse><vpc><vpcId>vpc-owned</vpcId></vpc></CreateVpcResponse>`
			case "ModifyVpcAttribute":
				body = `<ModifyVpcAttributeResponse><return>true</return></ModifyVpcAttributeResponse>`
			case "DescribeAvailabilityZones":
				body = `<DescribeAvailabilityZonesResponse><availabilityZoneInfo><item><zoneName>us-west-2a</zoneName><zoneId>usw2-az1</zoneId></item><item><zoneName>us-west-2b</zoneName><zoneId>usw2-az2</zoneId></item></availabilityZoneInfo></DescribeAvailabilityZonesResponse>`
			case "CreateSubnet":
				body = fmt.Sprintf(`<CreateSubnetResponse><subnet><subnetId>subnet-%s</subnetId></subnet></CreateSubnetResponse>`, r.Form.Get("AvailabilityZone"))
			case "CreateDBSubnetGroup":
				body = `<CreateDBSubnetGroupResponse><CreateDBSubnetGroupResult><DBSubnetGroup/></CreateDBSubnetGroupResult></CreateDBSubnetGroupResponse>`
			case "DescribeSubnets":
				body = `<DescribeSubnetsResponse><subnetSet><item><subnetId>subnet-owned</subnetId><vpcId>vpc-owned</vpcId><tagSet>`
				for key, value := range map[string]string{
					"Name": n.name, "RadiusCreationTimestamp": n.timestamp, networkKindTag: n.kind,
					networkRepositoryTag: n.repository, networkRunTag: n.runID, networkAttemptTag: n.attempt,
				} {
					body += fmt.Sprintf("<item><key>%s</key><value>%s</value></item>", key, value)
				}
				body += `</tagSet></item></subnetSet></DescribeSubnetsResponse>`
			case "DescribeDBClusters":
				pollCluster()
				items := ""
				if cluster {
					state := "available"
					for _, failure := range []string{"failed", "incompatible-network", "incompatible-restore"} {
						if scenario == "docdb-"+failure+"-owned" {
							state = failure
						}
					}
					if clusterDeleting {
						state = "deleting"
					}
					items = fmt.Sprintf(`<DBCluster><DBClusterIdentifier>%s</DBClusterIdentifier><DBClusterArn>arn:aws:rds:us-west-2:123456789012:cluster:%s</DBClusterArn><DBSubnetGroup>%s</DBSubnetGroup><Status>%s</Status></DBCluster>`, n.name, n.name, n.name, state)
				}
				body = `<DescribeDBClustersResponse><DescribeDBClustersResult><DBClusters>` + items + `</DBClusters></DescribeDBClustersResult></DescribeDBClustersResponse>`
			case "DescribeDBSubnetGroups":
				body = fmt.Sprintf(`<DescribeDBSubnetGroupsResponse><DescribeDBSubnetGroupsResult><DBSubnetGroups><DBSubnetGroup><VpcId>%s</VpcId><DBSubnetGroupArn>arn:aws:rds:us-west-2:123456789012:subgrp:%s</DBSubnetGroupArn></DBSubnetGroup></DBSubnetGroups></DescribeDBSubnetGroupsResult></DescribeDBSubnetGroupsResponse>`, n.id, n.name)
			case "ListTagsForResource":
				timestamp := n.timestamp
				if scenario == "docdb-foreign-cluster" {
					timestamp = "1800000000"
				}
				body = fmt.Sprintf(`<ListTagsForResourceResponse><ListTagsForResourceResult><TagList><Tag><Key>RadiusCreationTimestamp</Key><Value>%s</Value></Tag></TagList></ListTagsForResourceResult></ListTagsForResourceResponse>`, timestamp)
			case "DeleteDBCluster", "DeleteCluster":
				clusterDeletes++
				if strings.HasSuffix(scenario, "delete-denied") {
					fail("AccessDeniedException")
				} else if clusterDeletes == 1 || clusterDeleting {
					if action == "DeleteCluster" {
						fail("BadRequestException")
					} else {
						fail("InvalidDBClusterStateFault")
					}
				} else {
					clusterDeleting = true
					if action == "DeleteDBCluster" {
						require.Equal(t, n.name, r.Form.Get("DBClusterIdentifier"))
						require.Equal(t, "true", r.Form.Get("SkipFinalSnapshot"))
						body = `<DeleteDBClusterResponse><DeleteDBClusterResult><DBCluster/></DeleteDBClusterResult></DeleteDBClusterResponse>`
					} else {
						body, contentType = `{}`, "application/json"
					}
				}
			case "DescribeDBClusterSnapshots":
				require.Equal(t, n.name, r.Form.Get("DBClusterIdentifier"))
				require.Equal(t, "manual", r.Form.Get("SnapshotType"))
				if scenario == "docdb-snapshot-query-denied" {
					fail("AccessDeniedException")
					break
				}
				if snapshotDeleting {
					snapshotPolls++
					if snapshotPolls >= 2 {
						snapshot = false
					}
				}
				items := ""
				if snapshot {
					state := "available"
					if snapshotDeleting {
						state = "deleting"
					}
					items = fmt.Sprintf(`<DBClusterSnapshot><DBClusterSnapshotIdentifier>%s-final-1</DBClusterSnapshotIdentifier><Status>%s</Status></DBClusterSnapshot>`, n.name, state)
				}
				body = `<DescribeDBClusterSnapshotsResponse><DescribeDBClusterSnapshotsResult><DBClusterSnapshots>` + items + `</DBClusterSnapshots></DescribeDBClusterSnapshotsResult></DescribeDBClusterSnapshotsResponse>`
			case "DeleteDBClusterSnapshot":
				require.False(t, cluster, "snapshot cleanup started before cluster disappeared")
				snapshotDeletes++
				require.Equal(t, n.name+"-final-1", r.Form.Get("DBClusterSnapshotIdentifier"))
				if strings.HasSuffix(scenario, "snapshot-denied") {
					fail("AccessDeniedException")
				} else {
					snapshotDeleting = true
					body = `<DeleteDBClusterSnapshotResponse><DeleteDBClusterSnapshotResult><DBClusterSnapshot/></DeleteDBClusterSnapshotResult></DeleteDBClusterSnapshotResponse>`
				}
			case "ListClustersV2":
				pollCluster()
				contentType, body = "application/json", `{"clusterInfoList":[]}`
				if cluster {
					body = fmt.Sprintf(`{"clusterInfoList":[{"clusterName":%q,"clusterArn":"arn:aws:kafka:us-west-2:123456789012:cluster/owned/id"}]}`, n.name)
				}
			case "DescribeClusterV2":
				contentType = "application/json"
				body = fmt.Sprintf(`{"clusterInfo":{"clusterName":%q,"tags":{"RadiusCreationTimestamp":%q},"serverless":{"vpcConfigs":[{"subnetIds":["subnet-owned"]}]}}}`, n.name, n.timestamp)
			case "DeleteDBSubnetGroup":
				networkDeletes++
				require.Equal(t, n.name, r.Form.Get("DBSubnetGroupName"))
				if cluster {
					fail("AccessDeniedException")
				} else {
					subnetGroup = false
					body = `<DeleteDBSubnetGroupResponse/>`
				}
			case "DeleteSubnet":
				networkDeletes++
				require.Equal(t, "subnet-owned", r.Form.Get("SubnetId"))
				if cluster || subnetGroup {
					fail("AccessDeniedException")
				} else {
					subnet = false
					body = `<DeleteSubnetResponse><return>true</return></DeleteSubnetResponse>`
				}
			case "DeleteVpc":
				networkDeletes++
				require.Equal(t, n.id, r.Form.Get("VpcId"))
				if subnet || cluster {
					fail("AccessDeniedException")
				} else {
					vpcDeleting = true
					body = `<DeleteVpcResponse><return>true</return></DeleteVpcResponse>`
				}
			case "DescribeVpcs":
				if r.Form.Get("VpcId.1") == n.id && scenario == "docdb-local-snapshot-denied" && networkDeletes == 0 {
					body = `<DescribeVpcsResponse><vpcSet><item><vpcId>vpc-owned</vpcId><state>available</state></item></vpcSet></DescribeVpcsResponse>`
					break
				}
				vpcPolls++
				if cluster || subnetGroup || subnet {
					fail("AccessDeniedException")
					break
				}
				if vpcDeleting && vpcPolls >= 2 {
					vpc = false
				}
				if vpc {
					body = `<DescribeVpcsResponse><vpcSet><item><vpcId>vpc-owned</vpcId></item></vpcSet></DescribeVpcsResponse>`
				} else {
					fail("InvalidVpcID.NotFound")
				}
			default:
				t.Fatalf("unexpected AWS action %s %s %s", action, r.Method, r.URL.Path)
			}
			return &http.Response{
				StatusCode: status, Header: http.Header{"Content-Type": []string{contentType}},
				Body: io.NopCloser(strings.NewReader(body)), Request: r,
			}, nil
		})},
	}
	if scenario == "docdb-local-snapshot-denied" {
		docdbClient := docdb.NewFromConfig(cfg)
		subnetIDs := createTestNetwork(t.Context(), t, ec2.NewFromConfig(cfg), n.name, n.timestamp, n.kind, func() bool {
			return docDBSnapshotsDeleted(t, docdbClient, n.name)
		})
		createDocDBSubnetGroup(t.Context(), t, docdbClient, n.name, subnetIDs, n.timestamp)
		cleanupDocDBCluster(t, docdbClient, n.name)
	} else {
		recoverTestNetwork(t, cfg, n)
	}
}
