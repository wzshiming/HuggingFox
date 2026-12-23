package hub

import "context"

// ObjectStatus is where an LFS object's content stands on this hub.
type ObjectStatus struct {
	XetHash    string // set once the content is stored in xet storage
	Pending    bool   // a pull mirror fetches the content on first read and has not stored it yet
	Downloaded int64  // bytes of a pending object fetched so far
}

// ObjectStatusFunc reports an LFS object of repoName by its SHA-256 OID.
type ObjectStatusFunc func(ctx context.Context, repoName, oid string) ObjectStatus

// annotate adds HF's xetHash, and for content a mirror has not stored yet the bytes fetched so far.
func (h *Handler) annotate(ctx context.Context, repoName string, infos []pathInfo) {
	if h.opts.ObjectStatus == nil {
		return
	}
	for i := range infos {
		if infos[i].LFS == nil {
			continue
		}
		st := h.opts.ObjectStatus(ctx, repoName, infos[i].LFS.OID)
		infos[i].XetHash = st.XetHash
		if st.XetHash == "" && st.Pending {
			downloaded := min(max(st.Downloaded, 0), infos[i].LFS.Size)
			infos[i].Downloaded = &downloaded
		}
	}
}
