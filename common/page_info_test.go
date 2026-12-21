package common

import (
	"math"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestPageQueryBoundaries(t *testing.T) {
	maximum := strconv.Itoa(math.MaxInt)
	for _, tc := range []struct {
		query      string
		page, size int
	}{
		{"", 1, ItemsPerPage},
		{"p=2&page_size=5&ps=6&size=7", 2, 5},
		{"p=-3&page_size=-1", 1, ItemsPerPage},
		{"p=0&page_size=0&ps=25&size=15", 1, 25},
		{"p=2&page_size=x&ps=-4&size=7", 2, 7},
		{"p=4&page_size=200", 4, 100},
		{"p=" + maximum + "&page_size=1", math.MaxInt, 1},
		{"p=" + maximum + "&page_size=2", 1, 2},
		{"p=" + maximum + "0&page_size=" + maximum + "0", 1, ItemsPerPage},
		{"p=3&ps=" + maximum + "0&size=13", 3, 13},
	} {
		t.Run(tc.query, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("GET", "/?"+tc.query, nil)
			p := GetPageQuery(c)
			require.Equal(t, tc.page, p.Page)
			require.Equal(t, tc.size, p.PageSize)
			require.Equal(t, (tc.page-1)*tc.size, p.GetStartIdx())
			require.Equal(t, tc.page*tc.size, p.GetEndIdx())
		})
	}
}

func FuzzPageBounds(f *testing.F) {
	for _, n := range []int{math.MinInt, -1, 0, 1, math.MaxInt / 2, math.MaxInt} {
		f.Add(n, n, 17)
		f.Add(n, 100, math.MaxInt)
	}
	f.Fuzz(func(t *testing.T, page, size, total int) {
		p := PageInfo{Page: page, PageSize: size}
		if p.GetStartIdx() < 0 || p.GetEndIdx() <= p.GetStartIdx() || p.GetPageSize() < 1 || p.GetPageSize() > MaxPageSize {
			t.Fatalf("invalid page %+v", p)
		}
		total = max(total, 0)
		start, end := PageBounds(page, size, total)
		if start < 0 || end < start || end > total || end-start > MaxPageSize {
			t.Fatalf("invalid range [%d,%d) for %d", start, end, total)
		}
	})
}
