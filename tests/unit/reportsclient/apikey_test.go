package reportsclient_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"dashboardgo/internal/model"
)

func TestBothClientsSendTheKey(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"), r.URL.Path)
		_, _ = w.Write([]byte(`{"data":[],"page":{"has_more":false},"summary":{"count":0,"total":"0"}}`))
	}))
	defer srv.Close()

	_, err := documentsByStatus(srv.URL, model.DocumentsQuery{DocType: "estimate", Start: october.Start, End: october.End})
	require.NoError(t, err)
	fromReports := calls
	assert.Positive(t, fromReports)

	_, err = projected(t, srv, october.Start, model.Window{From: october.Start, To: october.Start.Add(48 * time.Hour)})
	require.NoError(t, err)
	assert.Greater(t, calls, fromReports)
}
