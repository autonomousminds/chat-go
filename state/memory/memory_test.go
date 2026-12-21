package memory_test

import (
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/state/memory"
	"github.com/autonomousminds/chat-go/state/statetest"
)

func TestStore(t *testing.T) {
	statetest.Run(t, func(*testing.T) chat.StateStore { return memory.New() })
}
