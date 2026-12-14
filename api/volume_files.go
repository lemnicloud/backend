package api

import (
	"time"
)

const FileTextLimit = 2 << 20
const FileChunk = 1 << 20
const FileIdle = 90 * time.Second

// FilePart is one piece of an S3 multipart upload.
type FilePart struct {
	Size           int64  `json:"size,omitempty"`
	ModifiedUnixMs int64  `json:"modified_unix_ms,omitempty"`
	Number         int    `json:"number,omitempty"`
	ETag           string `json:"etag,omitempty"`
}

type FileRequest struct {
	EmptyPage         bool       `json:"empty_page,omitempty"`
	UploadMarker      string     `json:"upload_marker,omitempty"`
	Cursor            string     `json:"cursor,omitempty"`
	Op                string     `json:"op"`
	Path              string     `json:"path"`
	Destination       string     `json:"destination,omitempty"`
	DestinationVolume string     `json:"destination_volume,omitempty"`
	Replace           bool       `json:"replace,omitempty"`
	Parents           bool       `json:"parents,omitempty"`
	Revision          string     `json:"revision,omitempty"`
	Content           string     `json:"content,omitempty"`
	Sort              string     `json:"sort,omitempty"`
	Desc              bool       `json:"desc,omitempty"`
	Page              int        `json:"page,omitempty"`
	Offset            int64      `json:"offset,omitempty"`
	Length            int64      `json:"length,omitempty"`
	Recursive         bool       `json:"recursive,omitempty"`
	Prefix            string     `json:"prefix,omitempty"`
	Delimiter         string     `json:"delimiter,omitempty"`
	MaxKeys           int        `json:"max_keys,omitempty"`
	UploadID          string     `json:"upload_id,omitempty"`
	PartNumber        int        `json:"part_number,omitempty"`
	Paths             []string   `json:"paths,omitempty"`
	Parts             []FilePart `json:"parts,omitempty"`
}
type FileOffer struct {
	ID        string      `json:"id"`
	Volume    string      `json:"volume"`
	Namespace string      `json:"namespace"`
	Request   FileRequest `json:"request"`
}
type FileEntry struct {
	Name     string    `json:"name"`
	Type     string    `json:"type"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}
type FileResponse struct {
	Next     string      `json:"next,omitempty"`
	Status   int         `json:"status"`
	Error    string      `json:"error,omitempty"`
	Entries  []FileEntry `json:"entries,omitempty"`
	Total    int         `json:"total,omitempty"`
	Content  string      `json:"content,omitempty"`
	Revision string      `json:"revision,omitempty"`
	Size     int64       `json:"size,omitempty"`
	ETag     string      `json:"etag,omitempty"`
	Modified time.Time   `json:"modified,omitempty"`
	UploadID string      `json:"upload_id,omitempty"`
	Parts    []FilePart  `json:"parts,omitempty"`
}
