package channel

import (
	"net/http"

	"github.com/vibeidle/morning/pkg/channel/model"
)

// UIProvider supplies a custom embedded Channel UI manifest and content-addressed asset serving.
// When nil, BotService defaults to morning's built-in "conversation" view.
// Serving and resolving UI assets short-circuits ahead of account authorization/offline gating (SPEC §1.1 & §6.1).
type UIProvider interface {
	Manifest() model.UIManifest
	ServeFile(w http.ResponseWriter, r *http.Request, fileID string) bool
	ResolveFile(fileID string) (string, bool)
}

func defaultUIManifest() model.UIManifest {
	return model.UIManifest{
		BuiltinView: "conversation",
	}
}
