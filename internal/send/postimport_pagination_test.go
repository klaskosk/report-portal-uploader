package send_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/klaskosk/report-portal-cli/pkg/client"
	"github.com/klaskosk/report-portal-cli/pkg/types"
	"github.com/klaskosk/report-portal-uploader/internal/send"
	"github.com/stretchr/testify/require"
)

type itemPageTransport func(*http.Request) (*http.Response, error)

// RoundTrip returns a fixture response to the real Report Portal HTTP client.
func (transport itemPageTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestClientPostImportAPI_paginatesItems(t *testing.T) {
	t.Parallel()

	type itemPage struct {
		count    int
		metadata *types.PageMetadata
	}

	offsetPages := []itemPage{
		{count: 300, metadata: &types.PageMetadata{
			Number:        new(int64(0)),
			Size:          new(int64(300)),
			TotalElements: new(int64(332)),
			TotalPages:    new(int64(2)),
		}},
		{count: 32, metadata: &types.PageMetadata{
			Number:        new(int64(1)),
			Size:          new(int64(300)),
			TotalElements: new(int64(332)),
			TotalPages:    new(int64(2)),
		}},
	}

	for _, test := range []struct {
		name     string
		parentID string
		pages    []itemPage
	}{
		{name: "launch with offset metadata", pages: offsetPages},
		{name: "children with offset metadata", parentID: "42", pages: offsetPages},
		{name: "total elements only", pages: []itemPage{
			{count: 200, metadata: &types.PageMetadata{TotalElements: new(int64(332))}},
			{count: 132, metadata: &types.PageMetadata{TotalElements: new(int64(332))}},
		}},
		{name: "total pages only", pages: []itemPage{
			{count: 300, metadata: &types.PageMetadata{TotalPages: new(int64(2))}},
			{count: 300, metadata: &types.PageMetadata{TotalPages: new(int64(2))}},
		}},
		{name: "full page without metadata", pages: []itemPage{{count: 300}, {count: 0}}},
		{name: "full page at server page size", pages: []itemPage{
			{count: 2, metadata: &types.PageMetadata{Size: new(int64(2))}},
			{count: 1, metadata: &types.PageMetadata{Size: new(int64(2))}},
		}},
		{name: "explicit hasNext overrides totals", pages: []itemPage{
			{count: 1, metadata: &types.PageMetadata{HasNext: new(true), TotalPages: new(int64(1))}},
			{count: 300, metadata: &types.PageMetadata{HasNext: new(false), TotalPages: new(int64(3))}},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var requests, itemsSent int

			transport := itemPageTransport(func(request *http.Request) (*http.Response, error) {
				require.Less(t, requests, len(test.pages), "unexpected page request")
				require.Equal(t, "/api/v1/demo/item", request.URL.Path)

				query := request.URL.Query()
				require.Equal(t, "10", query.Get("filter.eq.launchId"))
				require.Equal(t, test.parentID, query.Get("filter.eq.parentId"))
				require.Equal(t, strconv.Itoa(requests), query.Get("page.page"))
				require.Equal(t, "300", query.Get("page.size"))

				page := test.pages[requests]
				requests++

				content := make([]types.TestItemResource, page.count)
				for i := range content {
					itemsSent++
					content[i].Id = new(int64(itemsSent))
				}

				response := httptest.NewRecorder()
				response.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(response).Encode(types.PageTestItemResource{
					Content: &content,
					Page:    page.metadata,
				}))

				return response.Result(), nil
			})

			httpClient := &http.Client{Transport: transport}
			rpClient, err := client.New(
				"http://example.test",
				"token",
				client.WithHTTPClient(httpClient),
			)
			require.NoError(t, err)

			api := &send.ClientPostImportAPI{Client: rpClient}

			var items []types.TestItemResource
			if test.parentID == "" {
				items, err = api.ListLaunchItems(t.Context(), "demo", 10)
			} else {
				items, err = api.ListChildItems(t.Context(), "demo", 10, 42)
			}

			require.NoError(t, err)
			require.Equal(t, len(test.pages), requests)
			require.Len(t, items, itemsSent)

			for i, item := range items {
				require.Equal(t, new(int64(i+1)), item.Id)
			}
		})
	}
}
