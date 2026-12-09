package core

import (
	"sync"
	"testing"
)

func TestAtkRace(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				p, err := PDFPages(legitObjStm(100, 50))
				if err != nil || len(p) != 100 {
					t.Error(err)
				}
			} else {
				PDFPages(buildPDF("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [2 0 R] >>"))
			}
		}(i)
	}
	wg.Wait()
}
