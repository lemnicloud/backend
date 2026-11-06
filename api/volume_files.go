package api

import (
	"time"
)

const FileTextLimit = 2 << 20
const FileChunk = 32 << 10
const FileIdle = 90 * time.Second

type FileRequest struct {
	Cursor      string `json:"cursor,omitempty"`
	Op          string `json:"op"`
	Path        string `json:"path"`
	Destination string `json:"destination,omitempty"`
	Replace     bool   `json:"replace,omitempty"`
	Revision    string `json:"revision,omitempty"`
	Content     string `json:"content,omitempty"`
	Sort        string `json:"sort,omitempty"`
	Desc        bool   `json:"desc,omitempty"`
	Page        int    `json:"page,omitempty"`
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
}
