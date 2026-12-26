// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import "sync"

// VolumeCapable reports whether this process may keep workload volumes
// (probed once). A container writes its volume tree as its own user, often
// with modes only that user can read, and the agent must still read every
// file into the staging copy (CAP_DAC_READ_SEARCH), write the restored tree
// into directories the container owns (CAP_DAC_OVERRIDE), set modes and
// times on files it does not own (CAP_FOWNER) and give the tree the image's
// user (CAP_CHOWN); root has them all. An agent without them never declares
// workload_volumes and refuses a definition with volumes
// (volumes_unsupported, Options.NoVolumes): a volume it could not read
// whole would never be pushed again, one it could not restore never start.
var VolumeCapable = sync.OnceValue(volumeCapable)

// canChown reports whether this process may give a file any owner (root or
// CAP_CHOWN; probed once): only then does a volume keep its entries'
// owners (areasync.Spec.KeepOwners), else they take the image's user as
// before.
var canChown = sync.OnceValue(chownCapable)
