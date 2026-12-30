package memory_test

import (
	"context"
	"testing"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
	"github.com/Jinchenyuan/wego/scheduler/storetest"
)

func TestContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T) scheduler.Store {
		store, err := memory.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := store.Close(context.Background()); err != nil {
				t.Error(err)
			}
		})
		return store
	})
}
