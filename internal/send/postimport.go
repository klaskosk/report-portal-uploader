package send

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/klaskosk/report-portal-cli/pkg/client"
	"github.com/klaskosk/report-portal-cli/pkg/client/item"
	"github.com/klaskosk/report-portal-cli/pkg/client/log"
	"github.com/klaskosk/report-portal-cli/pkg/types"
)

const (
	postImportConcurrency  = 10
	postImportItemPageSize = 300
)

var (
	waitForLaunchItemsTimeout      = 2 * time.Minute
	waitForLaunchItemsPollInterval = 2 * time.Second
	waitForLaunchItemsTimingMu     sync.RWMutex
)

func waitForLaunchItemsTiming() (time.Duration, time.Duration) {
	waitForLaunchItemsTimingMu.RLock()
	defer waitForLaunchItemsTimingMu.RUnlock()

	return waitForLaunchItemsTimeout, waitForLaunchItemsPollInterval
}

// RPPostImportAPI abstracts post-import item and log operations.
type RPPostImportAPI interface {
	ListLaunchItems(
		ctx context.Context,
		project string,
		launchID int64,
	) ([]types.TestItemResource, error)
	ListChildItems(
		ctx context.Context,
		project string,
		launchID, parentID int64,
	) ([]types.TestItemResource, error)
	UpdateItemAttributes(
		ctx context.Context,
		project string,
		itemID int64,
		attributes []LaunchAttribute,
	) error
	CreateAttachmentLogs(
		ctx context.Context,
		project string,
		launchUUID, itemUUID string,
		attachments []string,
		attachmentsDir string,
	) error
}

// ClientPostImportAPI adapts report-portal-cli client to RPPostImportAPI.
type ClientPostImportAPI struct {
	Client *client.Client
}

// ListLaunchItems fetches all items in a launch with pagination.
func (api *ClientPostImportAPI) ListLaunchItems(
	ctx context.Context,
	project string,
	launchID int64,
) ([]types.TestItemResource, error) {
	items, err := api.listItems(ctx, project, client.WithItemLaunchID(launchID))
	if err != nil {
		return nil, fmt.Errorf("listing launch items: %w", err)
	}

	return items, nil
}

// ListChildItems fetches direct children of a parent item filtered by parentId.
func (api *ClientPostImportAPI) ListChildItems(
	ctx context.Context,
	project string,
	launchID, parentID int64,
) ([]types.TestItemResource, error) {
	items, err := api.listItems(
		ctx,
		project,
		client.WithItemLaunchID(launchID),
		client.WithItemParentID(parentID),
	)
	if err != nil {
		return nil, fmt.Errorf("listing child items for parent %d: %w", parentID, err)
	}

	return items, nil
}

// UpdateItemAttributes updates a single item with custom attributes.
func (api *ClientPostImportAPI) UpdateItemAttributes(
	ctx context.Context,
	project string,
	itemID int64,
	attributes []LaunchAttribute,
) error {
	if len(attributes) == 0 {
		return nil
	}

	attrs := make([]types.ItemAttributeResource, len(attributes))
	for i, attribute := range attributes {
		key := attribute.Key
		attrs[i] = types.ItemAttributeResource{
			Key:   &key,
			Value: attribute.Value,
		}
	}

	scope := api.Client.Project(project)

	_, err := scope.Items().Update(ctx, itemID, types.UpdateTestItemRQ{Attributes: &attrs})
	if err != nil {
		return fmt.Errorf("updating item %d: %w", itemID, err)
	}

	return nil
}

// CreateAttachmentLogs uploads attachments as ERROR-level logs on the item.
func (api *ClientPostImportAPI) CreateAttachmentLogs(
	ctx context.Context,
	project, launchUUID, itemUUID string,
	attachments []string,
	attachmentsDir string,
) error {
	if len(attachments) == 0 || attachmentsDir == "" {
		return nil
	}

	entries := make([]log.BatchLogEntry, 0, len(attachments))
	for _, relativePath := range attachments {
		// #nosec G304 -- attachment path resolved from testcase metadata
		data, err := os.ReadFile(filepath.Join(attachmentsDir, relativePath))
		if err != nil {
			return fmt.Errorf("reading attachment %q: %w", relativePath, err)
		}

		entries = append(entries, log.BatchLogEntry{
			LaunchUUID:     launchUUID,
			ItemUUID:       itemUUID,
			Level:          "ERROR",
			Message:        filepath.Base(relativePath),
			AttachmentName: filepath.Base(relativePath),
			AttachmentData: data,
		})
	}

	scope := api.Client.Project(project)

	_, err := scope.Logs().CreateBatch(ctx, entries...)
	if err != nil {
		return fmt.Errorf("creating attachment logs: %w", err)
	}

	return nil
}

// listItems retrieves all pages for a set of item filters.
func (api *ClientPostImportAPI) listItems(
	ctx context.Context,
	project string,
	filters ...item.ListTestItemsOption,
) ([]types.TestItemResource, error) {
	scope := api.Client.Project(project).Items()
	options := make([]item.ListTestItemsOption, 0, len(filters)+3)
	pageSize := client.WithItemPageSize(postImportItemPageSize)
	sortByID := client.WithItemSort("id,asc")
	pagination := itemPagination{seenIDs: make(map[int64]struct{})}

	var all []types.TestItemResource

	for page := int32(0); ; {
		options = append(options[:0], client.WithItemPageNumber(page), pageSize, sortByID)
		options = append(options, filters...)

		result, err := scope.List(ctx, options...)
		if err != nil {
			return nil, fmt.Errorf("fetching page %d: %w", page, err)
		}

		if result == nil || result.Content == nil {
			break
		}

		content := *result.Content

		err = pagination.recordIDs(content)
		if err != nil {
			return nil, fmt.Errorf("fetching page %d: %w", page, err)
		}

		all = append(all, content...)

		nextPage, err := pagination.nextPage(page, result.Page, len(content), len(all))
		if err != nil {
			return nil, fmt.Errorf("fetching page %d: %w", page, err)
		}

		if nextPage == 0 {
			break
		}

		page = nextPage
	}

	return all, nil
}

type itemPagination struct {
	firstPage int64
	seenIDs   map[int64]struct{}
}

// recordIDs rejects overlapping pages before their items can inflate the count.
func (pagination *itemPagination) recordIDs(content []types.TestItemResource) error {
	for _, entry := range content {
		if entry.Id == nil {
			continue
		}

		if _, seen := pagination.seenIDs[*entry.Id]; seen {
			return fmt.Errorf("item %d was already listed", *entry.Id)
		}

		pagination.seenIDs[*entry.Id] = struct{}{}
	}

	return nil
}

// nextPage returns zero once pagination is complete.
func (pagination *itemPagination) nextPage(
	requestedPage int32, metadata *types.PageMetadata, pageLength, itemsRead int,
) (int32, error) {
	responsePage := int64(requestedPage)
	if metadata != nil && metadata.Number != nil {
		responsePage = *metadata.Number
		if requestedPage == 0 && responsePage == 1 {
			// Report Portal treats request 0 as an alias for its first page, 1,
			// so literal server page numbers are requested from here on.
			// Detecting the one-based convention relies on the server echoing
			// page.number: if number is omitted, the offset sequence asks for
			// page 1, which a one-based server answers with its first page
			// again, and pagination stops on the duplicate-ID guard in
			// recordIDs instead of silently truncating the results.
			pagination.firstPage = responsePage
		} else if responsePage != int64(requestedPage) {
			return 0, fmt.Errorf("server returned page %d", responsePage)
		}
	}

	if !hasNextItemPage(metadata, responsePage-pagination.firstPage+1, pageLength, itemsRead) {
		return 0, nil
	}

	nextPage := responsePage + 1
	if nextPage < 1 || nextPage > math.MaxInt32 {
		return 0, errors.New("next page exceeds supported range")
	}

	return int32(nextPage), nil
}

// hasNextItemPage uses offset totals when Report Portal omits hasNext.
func hasNextItemPage(
	metadata *types.PageMetadata,
	pagesRead int64,
	pageLength, itemsRead int,
) bool {
	// An empty page always ends pagination, even when hasNext is present: a
	// server reporting hasNext alongside an empty content array would
	// otherwise keep the loop requesting pages forever.
	if pageLength == 0 {
		return false
	}

	if metadata != nil && metadata.HasNext != nil {
		return *metadata.HasNext
	}

	if metadata == nil {
		return pageLength >= postImportItemPageSize
	}

	if metadata.TotalPages != nil {
		return pagesRead < *metadata.TotalPages
	}

	if metadata.TotalElements != nil {
		return int64(itemsRead) < *metadata.TotalElements
	}

	if metadata.Size != nil && *metadata.Size > 0 {
		return int64(pageLength) >= *metadata.Size
	}

	return pageLength >= postImportItemPageSize
}

// RunPostImport applies item attributes and attachments from the TestCaseIndex.
func RunPostImport(
	ctx context.Context,
	api RPPostImportAPI,
	meta *Metadata,
	importResult ImportResult,
	index TestCaseIndex,
	attachmentsDir string,
) (WarningList, error) {
	if meta.DisableTestItemUpdater {
		return nil, nil
	}

	items, err := WaitForLaunchItems(
		ctx,
		api,
		meta.Project,
		importResult.LaunchID,
		len(index.Steps()),
	)
	if err != nil {
		return nil, err
	}

	byName := buildItemsByName(items)

	var warnings WarningList

	resolveParentItemIDs(index.Roots, byName, &warnings)

	err = resolveChildItemIDs(ctx, api, meta.Project, importResult.LaunchID, index.Roots)
	if err != nil {
		return warnings, err
	}

	work := collectUpdateWork(index.Roots, &warnings)
	runPostImportUpdates(ctx, api, meta, importResult, attachmentsDir, work, &warnings)

	return warnings, nil
}

func runPostImportUpdates(
	ctx context.Context,
	api RPPostImportAPI,
	meta *Metadata,
	importResult ImportResult,
	attachmentsDir string,
	work []*TestItem,
	warnings *WarningList,
) {
	sem := make(chan struct{}, postImportConcurrency)

	var (
		waitGroup sync.WaitGroup
		mutex     sync.Mutex
	)

	for _, task := range work {
		waitGroup.Add(1)

		go func(task *TestItem) {
			defer waitGroup.Done()

			sem <- struct{}{}
			defer func() { <-sem }()

			applyPostImportTask(
				ctx,
				api,
				meta,
				importResult,
				attachmentsDir,
				task,
				warnings,
				&mutex,
			)
		}(task)
	}

	waitGroup.Wait()
}

func applyPostImportTask(
	ctx context.Context,
	api RPPostImportAPI,
	meta *Metadata,
	importResult ImportResult,
	attachmentsDir string,
	task *TestItem,
	warnings *WarningList,
	mutex *sync.Mutex,
) {
	if task.rpItemID == nil || task.rpItemUUID == nil {
		mutex.Lock()
		warnings.Add(
			"postprocess",
			fmt.Sprintf("Matched item for %s %q lacks id/uuid", task.Type, task.Name),
		)
		mutex.Unlock()

		return
	}

	err := api.UpdateItemAttributes(ctx, meta.Project, *task.rpItemID, task.Properties)
	if err != nil {
		mutex.Lock()
		warnings.Add("postprocess", err.Error())
		mutex.Unlock()

		return
	}

	err = api.CreateAttachmentLogs(
		ctx,
		meta.Project,
		importResult.LaunchUUID,
		*task.rpItemUUID,
		task.Attachments,
		attachmentsDir,
	)
	if err != nil {
		mutex.Lock()
		warnings.Add("postprocess", err.Error())
		mutex.Unlock()
	}
}

// WaitForLaunchItems polls until launch items reach the expected count and stabilize.
func WaitForLaunchItems(
	ctx context.Context,
	api RPPostImportAPI,
	project string,
	launchID int64,
	expectedTestItems int,
) ([]types.TestItemResource, error) {
	timeout, pollInterval := waitForLaunchItemsTiming()
	deadline := time.Now().Add(timeout)

	target := expectedTestItems
	if target == 0 {
		target = 1
	}

	var lastCount int

	stablePolls := 0

	for {
		items, err := api.ListLaunchItems(ctx, project, launchID)
		if err != nil {
			return nil, fmt.Errorf("waiting for launch items: %w", err)
		}

		testCount := countLaunchTestItems(items)
		if testCount >= target && testCount == lastCount {
			stablePolls++
			if stablePolls >= 2 {
				return items, nil
			}
		} else {
			stablePolls = 0
		}

		lastCount = testCount

		if time.Now().After(deadline) {
			return nil, fmt.Errorf(
				"waiting for launch items: timed out after %v with %d of %d expected test items",
				timeout,
				testCount,
				target,
			)
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for launch items: %w", ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

func countLaunchTestItems(items []types.TestItemResource) int {
	count := 0

	for _, item := range items {
		if item.Type != nil && (*item.Type == "TEST" || *item.Type == "STEP") {
			count++
		}
	}

	return count
}

func buildItemsByName(items []types.TestItemResource) map[string][]types.TestItemResource {
	byName := make(map[string][]types.TestItemResource)

	for _, item := range items {
		if item.Name != nil {
			byName[*item.Name] = append(byName[*item.Name], item)
		}
	}

	return byName
}

// resolveParentItemIDs resolves TEST nodes by launch-wide name with index disambiguation.
func resolveParentItemIDs(
	roots []*TestItem,
	byName map[string][]types.TestItemResource,
	warnings *WarningList,
) {
	var walk func([]*TestItem)

	walk = func(nodes []*TestItem) {
		for _, item := range nodes {
			if item.Type == testItemTypeSuite {
				assignItemByName(item, byName, warnings)
			}

			walk(item.Children)
		}
	}

	walk(roots)
}

// resolveChildItemIDs fetches children of each resolved TEST node by parentId and matches by exact name.
func resolveChildItemIDs(
	ctx context.Context,
	api RPPostImportAPI,
	project string,
	launchID int64,
	roots []*TestItem,
) error {
	var walk func([]*TestItem) error

	walk = func(nodes []*TestItem) error {
		for _, item := range nodes {
			if item.Type == testItemTypeSuite && item.rpItemID != nil {
				rpChildren, err := api.ListChildItems(ctx, project, launchID, *item.rpItemID)
				if err != nil {
					return fmt.Errorf("listing child items for %q: %w", item.Name, err)
				}

				for _, jsonChild := range item.Children {
					rpChild := findRPItemByName(rpChildren, jsonChild.Name)
					if rpChild == nil {
						continue
					}

					jsonChild.rpItemID = rpChild.Id
					jsonChild.rpItemUUID = rpChild.Uuid
				}
			}

			err := walk(item.Children)
			if err != nil {
				return err
			}
		}

		return nil
	}

	return walk(roots)
}

func assignItemByName(
	item *TestItem,
	byName map[string][]types.TestItemResource,
	warnings *WarningList,
) {
	matches := byName[item.Name]
	if len(matches) == 0 {
		if itemNeedsUpdate(item) {
			warnings.Add(
				"postprocess",
				fmt.Sprintf("No Report Portal item matched %s %q", item.Type, item.Name),
			)
		}

		return
	}

	chosen := matches[0]
	if item.Index < len(matches) {
		chosen = matches[item.Index]
	}

	item.rpItemID = chosen.Id
	item.rpItemUUID = chosen.Uuid
}

func findRPItemByName(items []types.TestItemResource, name string) *types.TestItemResource {
	for i := range items {
		if items[i].Name != nil && *items[i].Name == name {
			return &items[i]
		}
	}

	return nil
}

func itemNeedsUpdate(item *TestItem) bool {
	return len(item.Properties) > 0 || len(item.Attachments) > 0
}

func collectUpdateWork(roots []*TestItem, warnings *WarningList) []*TestItem {
	var work []*TestItem

	var walk func([]*TestItem)

	walk = func(nodes []*TestItem) {
		for _, item := range nodes {
			if itemNeedsUpdate(item) {
				if item.rpItemID == nil || item.rpItemUUID == nil {
					warnings.Add(
						"postprocess",
						fmt.Sprintf("No Report Portal item matched %s %q", item.Type, item.Name),
					)
				} else {
					work = append(work, item)
				}
			}

			walk(item.Children)
		}
	}

	walk(roots)

	return work
}
