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

package execution

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/stretchr/testify/require"
)

func TestReaderIdentifiers(t *testing.T) {
	db := inmemory.NewClient()
	r := NewReader(db)
	recordID := "00000000-0000-0000-0000-000000000001"
	otherID := "00000000-0000-0000-0000-000000000002"
	opID := "00000000-0000-0000-0000-000000000003"
	recordKey, err := RecordKey(recordID)
	require.NoError(t, err)
	opKey, err := OperationKey(opID)
	require.NoError(t, err)
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey},
		Data: Record{ID: recordID, Status: RecordActive, ExpiresAt: time.Now().Add(time.Hour)}}))
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: opKey},
		Data: Operation{ID: opID, RecordID: recordID, Status: OperationQueued}}))
	_, err = r.GetOperation(t.Context(), recordID, opID)
	require.NoError(t, err)
	_, err = r.GetOperation(t.Context(), otherID, opID)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	_, _, err = r.GetRecord(t.Context(), otherID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	for _, id := range []string{"", "../escape", "/planes/radius/local", "AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA"} {
		_, _, err := r.GetRecord(t.Context(), id)
		require.ErrorIs(t, err, &database.ErrInvalid{})
		_, err = r.GetOperation(t.Context(), recordID, id)
		require.ErrorIs(t, err, &database.ErrInvalid{})
	}
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: opKey},
		Data: Operation{ID: opID, RecordID: recordID, Status: "unknown"}}))
	_, err = r.GetOperation(t.Context(), recordID, opID)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	for _, status := range []RecordStatus{"unknown", RecordClosed, RecordRevoked, RecordExpired} {
		require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey},
			Data: Record{ID: recordID, Status: status, ExpiresAt: time.Now().Add(time.Hour)}}))
		_, _, err = r.GetRecord(t.Context(), recordID)
		require.ErrorIs(t, err, &database.ErrInvalid{})
	}
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey}, Data: "malformed"}))
	_, _, err = r.GetRecord(t.Context(), recordID)
	require.Error(t, err)
	_, err = r.GetOperation(t.Context(), recordID, opID)
	require.Error(t, err)
}

type unavailableDB struct{ database.Client }

var errUnavailable = errors.New("backend unavailable")

func (unavailableDB) Get(context.Context, string, ...database.GetOptions) (*database.Object, error) {
	return nil, errUnavailable
}

func TestReaderDoesNotConvertUnavailableToMissing(t *testing.T) {
	r := NewReader(unavailableDB{})
	id := "00000000-0000-0000-0000-000000000001"
	_, _, err := r.GetRecord(t.Context(), id)
	require.ErrorIs(t, err, errUnavailable)
	require.NotErrorIs(t, err, &database.ErrNotFound{})
	_, err = r.GetOperation(t.Context(), id, id)
	require.ErrorIs(t, err, errUnavailable)
}

func TestReaderStoredResults(t *testing.T) {
	db := inmemory.NewClient()
	r := NewReader(db)
	recordID := "00000000-0000-0000-0000-000000000001"
	opID := "00000000-0000-0000-0000-000000000002"
	recordKey, err := RecordKey(recordID)
	require.NoError(t, err)
	opKey, err := OperationKey(opID)
	require.NoError(t, err)
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey},
		Data: Record{ID: recordID, Status: RecordActive, ExpiresAt: time.Now().Add(time.Hour)}}))
	for _, result := range []string{"", "null", `"text"`, "1700000000000000001", `{"broken":`} {
		t.Run(result, func(t *testing.T) {
			require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: opKey},
				Data: StoredOperation{Operation: Operation{ID: opID, RecordID: recordID, Status: OperationSucceeded}, Result: result}}))
			read, err := r.GetOperation(t.Context(), recordID, opID)
			if result == `{"broken":` {
				require.ErrorIs(t, err, &database.ErrInvalid{})
				require.Nil(t, read)
				return
			}
			require.NoError(t, err)
			require.Equal(t, result, string(read.Operation.Result))
		})
	}
}
