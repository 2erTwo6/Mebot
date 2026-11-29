package agent

import (
	"path/filepath"
	"strings"
	"time"
)

// maxVideoMessageBytes is a hard ceiling for the video channel. QQ accepts
// short MP4 video messages, but long or large ones fail often enough that
// anything above this size is delivered as a plain file instead. The model
// cannot override this; only the size decides.
const maxVideoMessageBytes int64 = 100 << 20

// deliveryChannel is the OneBot message channel used by send_file.
type deliveryChannel int

const (
	channelFile deliveryChannel = iota
	channelImage
	channelVideo
)

// classifyDelivery maps a file name to a channel by extension. Formats outside
// this list fall back to the file channel, which always works.
func classifyDelivery(path string) deliveryChannel {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return channelImage
	case ".mp4", ".m4v", ".mov":
		return channelVideo
	default:
		return channelFile
	}
}

// chooseDelivery applies the delivery rules:
//   - forceFile (the model asked for channel=file) always wins; images are a
//     soft constraint, so the model may deliver them as raw files;
//   - videos above maxVideoMessageBytes are always files (hard constraint);
//   - everything else follows its type.
func chooseDelivery(path string, size int64, forceFile bool) deliveryChannel {
	if forceFile {
		return channelFile
	}
	kind := classifyDelivery(path)
	if kind == channelVideo && size > maxVideoMessageBytes {
		return channelFile
	}
	return kind
}

const (
	// deliveryBaseTimeout covers connection setup and the protocol side's
	// upload bookkeeping; deliveryMinRate widens it for big uploads.
	deliveryBaseTimeout = 5 * time.Minute
	deliveryMaxTimeout  = 60 * time.Minute
	// deliveryMinRate is a conservative floor for the upload rate (2 MiB/s)
	// used only to size the timeout, never to reject a file.
	deliveryMinRate int64 = 2 << 20
)

// deliveryTimeout sizes the send_file budget from the file size so a slow but
// healthy upload is not killed by the fixed OneBot defaults.
func deliveryTimeout(size int64) time.Duration {
	if size < 0 {
		size = 0
	}
	d := deliveryBaseTimeout + time.Duration(size/deliveryMinRate)*time.Second
	if d > deliveryMaxTimeout {
		return deliveryMaxTimeout
	}
	return d
}
