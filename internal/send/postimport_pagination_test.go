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
		count       int
		firstItemID int64
		metadata    *types.PageMetadata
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

	oneBasedPages := []itemPage{
		{count: 300, metadata: &types.PageMetadata{
			Number:        new(int64(1)),
			Size:          new(int64(300)),
			TotalElements: new(int64(329)),
			TotalPages:    new(int64(2)),
		}},
		{count: 29, metadata: &types.PageMetadata{
			Number:        new(int64(2)),
			Size:          new(int64(300)),
			TotalElements: new(int64(329)),
			TotalPages:    new(int64(2)),
		}},
	}

	for _, test := range []struct {
		name        string
		parentID    string
		pages       []itemPage
		pageNumbers []int
		wantError   string
	}{
		{name: "launch with offset metadata", pages: offsetPages},
		{name: "children with offset metadata", parentID: "42", pages: offsetPages},
		{name: "launch with one-based metadata", pages: oneBasedPages, pageNumbers: []int{0, 2}},
		{name: "children with one-based metadata", parentID: "42", pages: oneBasedPages, pageNumbers: []int{0, 2}},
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
		{name: "empty page stops despite hasNext", pages: []itemPage{
			{count: 300, metadata: &types.PageMetadata{HasNext: new(true), TotalPages: new(int64(3))}},
			{count: 0, metadata: &types.PageMetadata{HasNext: new(true), TotalPages: new(int64(3))}},
		}},
		{name: "one-based server omitting page number", wantError: "item 1 was already listed", pages: []itemPage{
			{count: 300, metadata: &types.PageMetadata{TotalPages: new(int64(2))}},
			{count: 300, firstItemID: 1, metadata: &types.PageMetadata{TotalPages: new(int64(2))}},
		}},
		{name: "short final page without metadata", pages: []itemPage{
			{count: 300}, {count: 50},
		}},
		{name: "page number only", pageNumbers: []int{0, 2}, pages: []itemPage{
			{count: 300, metadata: &types.PageMetadata{Number: new(int64(1))}},
			{count: 29, metadata: &types.PageMetadata{Number: new(int64(2))}},
		}},
		{name: "repeated server page", pageNumbers: []int{0, 2}, wantError: "server returned page 1", pages: []itemPage{
			oneBasedPages[0], oneBasedPages[0],
		}},
		{name: "repeated items without metadata", wantError: "item 1 was already listed", pages: []itemPage{
			{count: 300}, {count: 1, firstItemID: 1},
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

				pageNumber := requests
				if test.pageNumbers != nil {
					pageNumber = test.pageNumbers[requests]
				}

				require.Equal(t, strconv.Itoa(pageNumber), query.Get("page.page"))
				require.Equal(t, "300", query.Get("page.size"))
				require.Equal(t, "id,asc", query.Get("page.sort"))

				page := test.pages[requests]
				requests++

				content := make([]types.TestItemResource, page.count)

				firstItemID := int64(itemsSent + 1)
				if page.firstItemID != 0 {
					firstItemID = page.firstItemID
				}

				for i := range content {
					content[i].Id = new(firstItemID + int64(i))
				}

				itemsSent += len(content)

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

			require.Equal(t, len(test.pages), requests)

			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				require.Nil(t, items)

				return
			}

			require.NoError(t, err)
			require.Len(t, items, itemsSent)

			for i, item := range items {
				require.Equal(t, new(int64(i+1)), item.Id)
			}
		})
	}
}
