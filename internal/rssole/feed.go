package rssole

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mmcdole/gofeed"
	"golang.org/x/exp/slog"
)

type feed struct {
	URL        string            `json:"url"`
	Name       string            `json:"name,omitempty"`     // optional override name
	Category   string            `json:"category,omitempty"` // optional grouping
	Scrape     *scrape           `json:"scrape,omitempty"`
	RecentLogs *limitLinesBuffer `json:"-"`

	ticker       *time.Ticker
	stopCh       chan struct{}
	updateCh     chan struct{}
	updatePeriod time.Duration
	lastPolled   time.Time
	feed         *gofeed.Feed
	mu           sync.RWMutex

	wrappedItems atomic.Pointer[[]*wrappedItem]
	log          *slog.Logger

	eTag         string
	lastModified time.Time

	lastSuccess time.Time
	lastError   time.Time

	// Dependencies injected via StartTickedUpdate
	readCache ReadCache
	activity  ActivityTracker
}

var (
	ErrNotModified = errors.New("not modified")

	gmtTimeZoneLocation *time.Location

	httpClientTimeout = 30 * time.Second

	httpClient = &http.Client{
		Timeout: httpClientTimeout,
	}
)

func init() {
	loc, err := time.LoadLocation("GMT")
	if err != nil {
		panic(err)
	}

	gmtTimeZoneLocation = loc
}

const maxRecentLogLines = 30

type limitLinesBuffer struct {
	MaxLines int
	*bytes.Buffer
}

func (llw *limitLinesBuffer) Write(p []byte) (int, error) {
	n, err := llw.Buffer.Write(p)

	numLines := strings.Count(llw.String(), "\n")
	if numLines > llw.MaxLines {
		cappedLines := strings.Join(
			strings.Split(llw.String(), "\n")[numLines-maxRecentLogLines:],
			"\n",
		)

		llw.Reset()
		llw.WriteString(cappedLines)
	}

	if err != nil {
		return n, fmt.Errorf("limitLinesBuffer write: %w", err)
	}

	return n, nil
}

func (f *feed) Init() {
	f.RecentLogs = &limitLinesBuffer{
		MaxLines: maxRecentLogLines,
		Buffer:   bytes.NewBufferString(""),
	}

	th := slog.NewTextHandler(io.MultiWriter(os.Stdout, f.RecentLogs), nil)
	f.log = slog.New(th).With("feed", f.URL)
}

func (f *feed) Link() string {
	if f.feed != nil {
		return f.feed.Link
	}

	return ""
}

func (f *feed) Title() string {
	if f.Name != "" {
		return f.Name
	}

	if f.feed != nil {
		return f.feed.Title
	}

	return f.URL
}

func (f *feed) UnreadItemCount() int {
	if f.feed == nil {
		return 0
	}

	cnt := 0

	for _, item := range f.Items() {
		if item.IsUnread {
			cnt++
		}
	}

	return cnt
}

func (f *feed) Items() []*wrappedItem {
	items := f.wrappedItems.Load()
	if items == nil {
		return nil
	}

	return *items
}

func (f *feed) Update() error {
	var feed *gofeed.Feed

	fp := gofeed.NewParser()

	if f.Scrape != nil {
		f.log.Info("Scraping website pages", "urls", f.Scrape.URLs)

		pseudoRss, err := f.Scrape.GeneratePseudoRssFeed()
		if err != nil {
			return fmt.Errorf("rss GeneratePseudoRssFeed %s %w", f.URL, err)
		}

		f.log.Info("Parsing pseudo feed")

		feed, err = fp.ParseString(pseudoRss)
		if err != nil {
			return fmt.Errorf("rss parsestring %s %w", f.URL, err)
		}
	} else {
		f.log.Info("Fetching and parsing feed", "url", f.URL)

		req, err := http.NewRequest(http.MethodGet, f.URL, nil)
		if err != nil {
			return fmt.Errorf("cannot create new request: %w", err)
		}

		req.Header.Set("User-Agent", "Gofeed/1.0")

		if f.eTag != "" {
			req.Header.Set("If-None-Match", fmt.Sprintf(`"%s"`, f.eTag))
		}

		req.Header.Set("If-Modified-Since", f.lastModified.In(gmtTimeZoneLocation).Format(time.RFC1123))

		resp, err := httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("unable to do request: %w", err)
		}

		if resp != nil {
			defer func() {
				ce := resp.Body.Close()
				if ce != nil {
					err = ce
				}
			}()
		}

		if resp.StatusCode == http.StatusNotModified {
			f.freshenUrlsInReadCache()

			return ErrNotModified
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return gofeed.HTTPError{
				StatusCode: resp.StatusCode,
				Status:     resp.Status,
			}
		}

		feed, err = fp.Parse(resp.Body)
		if err != nil {
			return fmt.Errorf("rss parseurl %s %w", f.URL, err)
		}

		if eTag := resp.Header.Get("Etag"); eTag != "" {
			f.eTag = eTag
		}

		if lastModified := resp.Header.Get("Last-Modified"); lastModified != "" {
			parsed, err := time.ParseInLocation(time.RFC1123, lastModified, gmtTimeZoneLocation)
			if err == nil {
				f.lastModified = parsed
			}
		}
	}

	f.mu.Lock()
	f.feed = feed
	f.mu.Unlock()

	newItems := make([]*wrappedItem, len(feed.Items))

	f.log.Info("Items in feed", "length", len(feed.Items))

	for idx, item := range feed.Items {
		wItem := &wrappedItem{
			Feed: f,
			Item: item,
		}
		wItem.IsUnread = f.readCache.IsUnread(wItem.MarkReadID())
		newItems[idx] = wItem
	}

	sort.Slice(newItems, func(i, j int) bool {
		// unread always higher than read
		if newItems[i].IsUnread && !newItems[j].IsUnread {
			return true
		}

		if !newItems[i].IsUnread && newItems[j].IsUnread {
			return false
		}

		iDate := newItems[i].UpdatedParsed
		if iDate == nil {
			iDate = newItems[i].PublishedParsed
		}

		jDate := newItems[j].UpdatedParsed
		if jDate == nil {
			jDate = newItems[j].PublishedParsed
		}

		if iDate != nil && jDate != nil {
			return jDate.Before(*iDate)
		}

		return false // retain current order
	})

	f.wrappedItems.Store(&newItems)

	f.log.Info("Finished updating feed")

	f.freshenUrlsInReadCache()

	f.readCache.Persist()

	f.activity.UpdateLastModified()

	return nil
}

func (f *feed) freshenUrlsInReadCache() {
	// extend the life of anything valid still in the
	// read cache.
	for _, wi := range f.Items() {
		f.readCache.ExtendLifeIfFound(wi.MarkReadID())
	}
}

func (f *feed) StartTickedUpdate(updateTime time.Duration, readCache ReadCache, activity ActivityTracker) {
	if f.ticker != nil {
		return // already running
	}

	f.readCache = readCache
	f.activity = activity

	f.log.Info("Starting feed update ticker", "duration", updateTime)
	f.ticker = time.NewTicker(updateTime)
	f.stopCh = make(chan struct{})
	f.updateCh = make(chan struct{}, 1)
	f.updatePeriod = updateTime

	// Keep this run's channels even if StopTickedUpdate clears the feed fields.
	ticks, stop, updates := f.ticker.C, f.stopCh, f.updateCh
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-ticks:
				if activity.IsIdle() {
					f.log.Info("Skipping update, no active clients")

					continue
				}

				f.doUpdate()
			case <-updates:
				f.doUpdate()
			}
		}
	}()

	// Trigger initial update
	f.RequestUpdate()
}

func (f *feed) doUpdate() {
	if time.Since(f.lastPolled) < f.updatePeriod-time.Second {
		return // too soon
	}

	f.lastPolled = time.Now()

	if err := f.Update(); err != nil {
		if !errors.Is(err, ErrNotModified) {
			f.log.Error("update failed", "error", err)
			f.recordError()
		}
	} else {
		f.recordSuccess()
	}
}

// RequestUpdate signals the feed to update. Non-blocking; if an update
// is already pending, this is a no-op.
func (f *feed) RequestUpdate() {
	select {
	case f.updateCh <- struct{}{}:
	default:
		// update already pending
	}
}

func (f *feed) ChangeTickedUpdate(d time.Duration) {
	if f.ticker != nil {
		f.log.Info("Update ticker", "update", d)
		f.ticker.Reset(d)
		f.updatePeriod = d
	}
}

func (f *feed) StopTickedUpdate() {
	if f.ticker != nil {
		f.log.Info("Stopped update ticker")
		f.ticker.Stop()
		close(f.stopCh)
		f.ticker = nil
		f.stopCh = nil
		f.updateCh = nil
	}
}

func (f *feed) ID() string {
	hash := md5.Sum([]byte(f.URL))

	return hex.EncodeToString(hash[:])
}

func (f *feed) recordSuccess() {
	f.mu.Lock()
	f.lastSuccess = time.Now()
	f.mu.Unlock()
}

func (f *feed) recordError() {
	f.mu.Lock()
	f.lastError = time.Now()
	f.mu.Unlock()
}

// HasRecentError returns true if the last update failed
// (lastError is more recent than lastSuccess).
// Caller must hold f.mu.RLock.
func (f *feed) HasRecentError() bool {
	return f.lastError.After(f.lastSuccess)
}
