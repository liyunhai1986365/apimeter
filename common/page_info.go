package common

import (
	"math"
	"strconv"

	"github.com/gin-gonic/gin"
)

type PageInfo struct {
	Page     int `json:"page"`      // page num 页码
	PageSize int `json:"page_size"` // page size 页大小

	Total int `json:"total"` // 总条数，后设置
	Items any `json:"items"` // 数据，后设置
}

const MaxPageSize = 100

func NormalizePageSize(size int) int {
	if size <= 0 {
		size = ItemsPerPage
	}
	return min(max(size, 1), MaxPageSize)
}

// Validate the exclusive end as well as the offset. Some consumers need
// offset + size for a slice or SQL limit, even when the offset alone fits.
func (p *PageInfo) GetPage() int {
	if p.Page < 1 || p.Page > math.MaxInt/p.GetPageSize() {
		return 1
	}
	return p.Page
}

func (p *PageInfo) GetPageSize() int {
	return NormalizePageSize(p.PageSize)
}

func (p *PageInfo) GetStartIdx() int {
	return (p.GetPage() - 1) * p.GetPageSize()
}

func (p *PageInfo) GetEndIdx() int {
	return p.GetPage() * p.GetPageSize()
}

// PageBounds clips an offset page to a slice, without adding to an unchecked offset.
func PageBounds(offset, size, total int) (int, int) {
	start := min(max(0, offset), total)
	return start, start + min(NormalizePageSize(size), total-start)
}

func (p *PageInfo) SetTotal(total int) {
	p.Total = total
}

func (p *PageInfo) SetItems(items any) {
	p.Items = items
}

func GetPageQuery(c *gin.Context) *PageInfo {
	page, err := strconv.Atoi(c.Query("p"))
	if err != nil {
		page = 1
	}
	info := &PageInfo{Page: page}
	// Keep the legacy ps and size aliases in their original priority order.
	for _, key := range []string{"page_size", "ps", "size"} {
		if n, err := strconv.Atoi(c.Query(key)); err == nil && n > 0 {
			info.PageSize = n
			break
		}
	}
	info.PageSize = info.GetPageSize()
	info.Page = info.GetPage()
	return info
}
