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
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/docdb"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/kafka"
	"github.com/stretchr/testify/require"
)

const (
	networkRepositoryTag = "RadiusTestRepository"
	networkRunTag        = "RadiusTestRunID"
	networkAttemptTag    = "RadiusTestRunAttempt"
	networkKindTag       = "RadiusTestNetworkKind"
)

type testNetwork struct {
	id, name, timestamp, repository, runID, attempt, kind string
}

func testNetworkTags(name, timestamp, kind string) ([]ec2types.Tag, error) {
	tags := []ec2types.Tag{
		{Key: aws.String("Name"), Value: aws.String(name)},
		{Key: aws.String("RadiusCreationTimestamp"), Value: aws.String(timestamp)},
		{Key: aws.String(networkKindTag), Value: aws.String(kind)},
	}
	repository, runID, attempt := os.Getenv("GITHUB_REPOSITORY"), os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_RUN_ATTEMPT")
	if repository == "" && runID == "" && attempt == "" {
		return tags, nil // Local runs still use test-local cleanup.
	}
	if repository == "" || !positiveInteger(runID) || !positiveInteger(attempt) {
		return nil, fmt.Errorf("incomplete GitHub ownership for test network %s", name)
	}
	return append(tags,
		ec2types.Tag{Key: aws.String(networkRepositoryTag), Value: aws.String(repository)},
		ec2types.Tag{Key: aws.String(networkRunTag), Value: aws.String(runID)},
		ec2types.Tag{Key: aws.String(networkAttemptTag), Value: aws.String(attempt)},
	), nil
}

func positiveInteger(value string) bool {
	n, err := strconv.ParseUint(value, 10, 64)
	return err == nil && n > 0
}

func networkTag(tags []ec2types.Tag, key string) string {
	for _, tag := range tags {
		if aws.ToString(tag.Key) == key {
			return aws.ToString(tag.Value)
		}
	}
	return ""
}

func ownedTestNetwork(vpc ec2types.Vpc, repository string) (testNetwork, error) {
	n := testNetwork{
		id: aws.ToString(vpc.VpcId), name: networkTag(vpc.Tags, "Name"),
		timestamp:  networkTag(vpc.Tags, "RadiusCreationTimestamp"),
		repository: networkTag(vpc.Tags, networkRepositoryTag),
		runID:      networkTag(vpc.Tags, networkRunTag), attempt: networkTag(vpc.Tags, networkAttemptTag),
		kind: networkTag(vpc.Tags, networkKindTag),
	}
	if repository == "" || n.repository != repository || n.id == "" ||
		!strings.HasPrefix(n.name, "radiusfunctionaltest-") ||
		!positiveInteger(n.timestamp) || !positiveInteger(n.runID) || !positiveInteger(n.attempt) ||
		(n.kind != "docdb" && n.kind != "msk") {
		return testNetwork{}, fmt.Errorf("refusing VPC %s: invalid test ownership tags", n.id)
	}
	return n, nil
}

func (n testNetwork) selected(runID, attempt string, now time.Time) bool {
	if runID != "" {
		return n.runID == runID && n.attempt == attempt
	}
	created, err := strconv.ParseInt(n.timestamp, 10, 64)
	return err == nil && now.Sub(time.Unix(created, 0)) >= 6*time.Hour
}

// Test_AWSCleanupNetworks runs in a separate, trusted workflow after the test runner exits.
// The scheduled invocation recovers old networks if a runner or cleanup workflow was lost.
func Test_AWSCleanupNetworks(t *testing.T) {
	mode := os.Getenv("RADIUS_TEST_AWS_NETWORK_CLEANUP")
	if mode == "" {
		t.Skip("only run by the AWS network cleanup workflow")
	}
	require.Contains(t, []string{"run", "stale"}, mode)
	repository := os.Getenv("GITHUB_REPOSITORY")
	require.NotEmpty(t, repository)
	token := os.Getenv("GITHUB_TOKEN")
	require.NotEmpty(t, token)
	var runID, attempt string
	if mode == "run" {
		runID, attempt = os.Getenv("CLEANUP_RUN_ID"), os.Getenv("CLEANUP_RUN_ATTEMPT")
		require.True(t, positiveInteger(runID) && positiveInteger(attempt), "missing cleanup run/attempt")
	}

	ctx := t.Context()
	cfg := loadAWSConfig(ctx, t)
	client := ec2.NewFromConfig(cfg)
	pages := ec2.NewDescribeVpcsPaginator(client, &ec2.DescribeVpcsInput{
		Filters: []ec2types.Filter{{Name: aws.String("tag:" + networkRepositoryTag), Values: []string{repository}}},
	})
	apiURL := os.Getenv("GITHUB_API_URL")
	require.NotEmpty(t, apiURL)
	httpClient := &http.Client{Timeout: 30 * time.Second}
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		require.NoError(t, err)
		for _, vpc := range page.Vpcs {
			n, err := ownedTestNetwork(vpc, repository)
			if err != nil {
				t.Error(err)
				continue
			}
			if !n.selected(runID, attempt, time.Now()) {
				continue
			}
			t.Run(n.id, func(t *testing.T) {
				t.Parallel()
				completed, err := networkRunCompleted(t.Context(), httpClient, apiURL, token, n)
				require.NoError(t, err)
				if !completed {
					t.Logf("keeping %s: run %s attempt %s is still active", n.id, n.runID, n.attempt)
					return
				}
				recoverTestNetwork(t, cfg, n)
			})
		}
	}
}

func networkRunCompleted(ctx context.Context, client *http.Client, apiURL, token string, n testNetwork) (bool, error) {
	url := fmt.Sprintf("%s/repos/%s/actions/runs/%s/attempts/%s", strings.TrimRight(apiURL, "/"), n.repository, n.runID, n.attempt)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/vnd.github+json")
	response, err := client.Do(request)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false, fmt.Errorf("cannot verify run %s attempt %s: GitHub returned %s", n.runID, n.attempt, response.Status)
	}
	var run struct {
		ID         uint64 `json:"id"`
		RunAttempt uint64 `json:"run_attempt"`
		Status     string `json:"status"`
	}
	if err := json.NewDecoder(response.Body).Decode(&run); err != nil {
		return false, err
	}
	if strconv.FormatUint(run.ID, 10) != n.runID || strconv.FormatUint(run.RunAttempt, 10) != n.attempt {
		return false, fmt.Errorf("GitHub returned a different run/attempt for VPC %s", n.id)
	}
	switch run.Status {
	case "completed":
		return true, nil
	case "queued", "in_progress", "waiting", "pending", "requested":
		return false, nil
	default:
		return false, fmt.Errorf("unknown GitHub run status %q for VPC %s", run.Status, n.id)
	}
}

func recoverTestNetwork(t *testing.T, cfg aws.Config, n testNetwork) {
	t.Helper()
	ctx := t.Context()
	client := ec2.NewFromConfig(cfg)
	var subnetIDs []string
	pages := ec2.NewDescribeSubnetsPaginator(client, &ec2.DescribeSubnetsInput{
		Filters: []ec2types.Filter{{Name: aws.String("vpc-id"), Values: []string{n.id}}},
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		require.NoError(t, err)
		for _, subnet := range page.Subnets {
			require.Equal(t, n.id, aws.ToString(subnet.VpcId))
			for key, expected := range map[string]string{
				"Name": n.name, "RadiusCreationTimestamp": n.timestamp,
				networkRepositoryTag: n.repository, networkRunTag: n.runID, networkAttemptTag: n.attempt, networkKindTag: n.kind,
			} {
				require.Equal(t, expected, networkTag(subnet.Tags, key), "refusing unowned subnet %s", aws.ToString(subnet.SubnetId))
			}
			subnetIDs = append(subnetIDs, aws.ToString(subnet.SubnetId))
		}
	}

	// Validate the named dependent resource before registering any destructive cleanup.
	if n.kind == "docdb" {
		docdbClient := docdb.NewFromConfig(cfg)
		cluster, err := docDBCluster(ctx, docdbClient, n.name)
		require.NoError(t, err)
		if cluster != nil {
			require.Equal(t, n.name, aws.ToString(cluster.DBSubnetGroup))
			requireDocDBFixtureTag(ctx, t, docdbClient, cluster.DBClusterArn, n.timestamp)
		}
		groups, err := docdbClient.DescribeDBSubnetGroups(ctx, &docdb.DescribeDBSubnetGroupsInput{DBSubnetGroupName: aws.String(n.name)})
		if errorCode(err) != "DBSubnetGroupNotFoundFault" {
			require.NoError(t, err)
			require.Len(t, groups.DBSubnetGroups, 1)
			require.Equal(t, n.id, aws.ToString(groups.DBSubnetGroups[0].VpcId))
			requireDocDBFixtureTag(ctx, t, docdbClient, groups.DBSubnetGroups[0].DBSubnetGroupArn, n.timestamp)
		}
		t.Cleanup(func() {
			if docDBSnapshotsDeleted(t, docdbClient, n.name) {
				deleteTestNetwork(t, client, n.id, &subnetIDs)
			}
		})
		t.Cleanup(func() { deleteDocDBSubnetGroup(t, docdbClient, n.name) })
		cleanupDocDBCluster(t, docdbClient, n.name)
		return
	}

	kafkaClient := kafka.NewFromConfig(cfg)
	arns, err := listMSKClusters(ctx, kafkaClient, n.name)
	require.NoError(t, err)
	for _, arn := range arns {
		cluster, err := kafkaClient.DescribeClusterV2(ctx, &kafka.DescribeClusterV2Input{ClusterArn: aws.String(arn)})
		require.NoError(t, err)
		require.NotNil(t, cluster.ClusterInfo)
		require.Equal(t, n.name, aws.ToString(cluster.ClusterInfo.ClusterName))
		require.Equal(t, n.timestamp, cluster.ClusterInfo.Tags["RadiusCreationTimestamp"], "refusing unowned MSK cluster %s", arn)
		require.NotNil(t, cluster.ClusterInfo.Serverless, "refusing a non-serverless cluster %s", arn)
		require.NotEmpty(t, cluster.ClusterInfo.Serverless.VpcConfigs)
		for _, vpc := range cluster.ClusterInfo.Serverless.VpcConfigs {
			require.NotEmpty(t, vpc.SubnetIds)
			for _, subnet := range vpc.SubnetIds {
				require.Contains(t, subnetIDs, subnet, "refusing an MSK cluster outside VPC %s", n.id)
			}
		}
	}
	t.Cleanup(func() { deleteTestNetwork(t, client, n.id, &subnetIDs) })
	cleanupMSKClusters(t, kafkaClient, n.name)
}

func requireDocDBFixtureTag(ctx context.Context, t *testing.T, client *docdb.Client, arn *string, timestamp string) {
	t.Helper()
	require.NotEmpty(t, aws.ToString(arn))
	tags, err := client.ListTagsForResource(ctx, &docdb.ListTagsForResourceInput{ResourceName: arn})
	require.NoError(t, err)
	for _, tag := range tags.TagList {
		if aws.ToString(tag.Key) == "RadiusCreationTimestamp" && aws.ToString(tag.Value) == timestamp {
			return
		}
	}
	t.Fatalf("refusing unowned DocumentDB resource %s", aws.ToString(arn))
}
