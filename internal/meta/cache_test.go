package meta

import (
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

func TestCacheForgetsAfterAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c Cache[string]
		c.Put("a", "Ada")
		time.Sleep(cacheTTL - 1)
		if v, ok := c.Get("a"); !ok || v != "Ada" {
			t.Errorf("Get = %q, %v before the hour is over", v, ok)
		}
		time.Sleep(time.Nanosecond)
		if v, ok := c.Get("a"); ok {
			t.Errorf("Get = %q after an hour", v)
		}
	})
}

func TestCacheIsBounded(t *testing.T) {
	var c Cache[int]
	for i := range cacheSize + 10 {
		c.Put(strconv.Itoa(i), i)
	}
	if len(c.entries) != cacheSize {
		t.Errorf("%d entries, want %d", len(c.entries), cacheSize)
	}
	if _, ok := c.Get(strconv.Itoa(cacheSize + 9)); !ok {
		t.Error("the newest entry was dropped")
	}
}
