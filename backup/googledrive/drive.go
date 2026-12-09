// Package googledrive implements the Google Drive backup destination. OAuth UI and
// connection storage belong to the control plane, not the export worker.
package googledrive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"time"

	"angelcloud/backend/api"
	"angelcloud/backend/backup"
	"golang.org/x/oauth2"
)

var ErrReconnect = errors.New("Reconnect Google Drive and update this schedule's destination.")
var ErrUnavailable = errors.New("Google Drive could not complete the backup. Check available storage and try again.")
var ID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

const chunkSize = 8 << 20

type Client struct {
	http        *http.Client
	api, upload string
}

func New(ctx context.Context, c api.GoogleDriveDestination) *Client {
	conf := OAuthConfig(c.ClientID, c.ClientSecret, "")
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: 2 * time.Minute})
	client := oauth2.NewClient(ctx, conf.TokenSource(ctx, &oauth2.Token{RefreshToken: c.RefreshToken}))
	client.Timeout = 2 * time.Minute
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{http: client, api: "https://www.googleapis.com/drive/v3", upload: "https://www.googleapis.com/upload/drive/v3"}
}
func OAuthConfig(id, secret, redirect string) oauth2.Config {
	return oauth2.Config{ClientID: id, ClientSecret: secret, RedirectURL: redirect, Scopes: []string{"https://www.googleapis.com/auth/drive.file"}, Endpoint: oauth2.Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token"}}
}

// UserPhoto is the connected account's profile picture, or "" when it has none.
// The Drive about endpoint is available to the same drive.file scope as the exports.
func (c *Client) UserPhoto(ctx context.Context) (string, error) {
	res, err := c.request(ctx, "GET", c.api+"/about?fields=user(photoLink)", nil)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", ErrUnavailable
	}
	var about struct {
		User struct {
			PhotoLink string `json:"photoLink"`
		} `json:"user"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&about); err != nil {
		return "", ErrUnavailable
	}
	photo := about.User.PhotoLink
	u, err := url.Parse(photo)
	if err != nil || u.Scheme != "https" || u.Host == "" || len(photo) > 512 {
		return "", nil
	}
	return photo, nil
}

type File struct {
	ID         string            `json:"id"`
	Size       json.Number       `json:"size"`
	Created    string            `json:"createdTime"`
	Properties map[string]string `json:"appProperties"`
}

func (c *Client) request(ctx context.Context, method, target string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	if res.StatusCode == 401 {
		res.Body.Close()
		return nil, ErrReconnect
	}
	return res, nil
}
func (c *Client) CreateFolder(ctx context.Context, name string) (string, error) {
	raw, _ := json.Marshal(map[string]string{"name": name, "mimeType": "application/vnd.google-apps.folder"})
	res, err := c.request(ctx, "POST", c.api+"/files?fields=id", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 && res.StatusCode != 201 {
		return "", ErrUnavailable
	}
	var file File
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&file) != nil || !ID.MatchString(file.ID) {
		return "", ErrUnavailable
	}
	return file.ID, nil
}
func (c *Client) files(ctx context.Context, query string) ([]File, error) {
	var files []File
	page := ""
	for {
		q := url.Values{"q": {query}, "spaces": {"drive"}, "pageSize": {"1000"}, "fields": {"nextPageToken,files(id,size,createdTime,appProperties)"}}
		if page != "" {
			q.Set("pageToken", page)
		}
		res, err := c.request(ctx, "GET", c.api+"/files?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		var list struct {
			Files []File `json:"files"`
			Next  string `json:"nextPageToken"`
		}
		err = json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&list)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			return nil, ErrUnavailable
		}
		files = append(files, list.Files...)
		if len(files) > 100000 {
			return nil, ErrUnavailable
		}
		if list.Next == "" {
			return files, nil
		}
		page = list.Next
	}
}
func selector(key, value string) string {
	return "appProperties has { key='" + key + "' and value='" + value + "' }"
}
func (c *Client) Find(ctx context.Context, e backup.Export) (backup.Result, bool, error) {
	if !ID.MatchString(e.ID) || !ID.MatchString(e.Namespace) || !ID.MatchString(e.ScheduleID) {
		return backup.Result{}, false, ErrUnavailable
	}
	files, err := c.files(ctx, "trashed=false and "+selector("angelcloud_backup", e.ID)+" and "+selector("angelcloud_namespace", e.Namespace))
	if err != nil {
		return backup.Result{}, false, err
	}
	if len(files) == 0 {
		return backup.Result{}, false, nil
	}
	n, sizeErr := files[0].Size.Int64()
	if sizeErr != nil || n < 0 || !ID.MatchString(files[0].ID) {
		return backup.Result{}, false, ErrUnavailable
	}
	return backup.Result{FileID: files[0].ID, Bytes: n}, true, nil
}

// InFolder binds the destination without exposing provider settings to the archive code.
type Folder struct {
	*Client
	ID string
}

func (f *Folder) Upload(ctx context.Context, e backup.Export, input io.Reader, sent func(int64)) (backup.Result, error) {
	if !ID.MatchString(f.ID) {
		return backup.Result{}, ErrUnavailable
	}
	metadata, _ := json.Marshal(map[string]any{"name": e.Filename, "parents": []string{f.ID}, "mimeType": "application/zstd", "appProperties": map[string]string{"angelcloud_backup": e.ID, "angelcloud_namespace": e.Namespace, "angelcloud_schedule": e.ScheduleID}})
	res, err := f.request(ctx, "POST", f.upload+"/files?uploadType=resumable&fields=id,size", bytes.NewReader(metadata))
	if err != nil {
		return backup.Result{}, err
	}
	session := res.Header.Get("Location")
	res.Body.Close()
	u, err := url.Parse(session)
	if err != nil || res.StatusCode != 200 || u.Scheme != "https" || u.Host != "www.googleapis.com" || u.User != nil {
		return backup.Result{}, ErrUnavailable
	}
	reader := bufio.NewReader(input)
	var offset int64
	buffer := make([]byte, chunkSize)
	for {
		n, readErr := io.ReadFull(reader, buffer)
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			return backup.Result{}, ErrUnavailable
		}
		final := readErr != nil
		if !final {
			if _, peekErr := reader.Peek(1); peekErr == io.EOF {
				final = true
			} else if peekErr != nil {
				return backup.Result{}, ErrUnavailable
			}
		}
		total := "*"
		if final {
			total = fmt.Sprint(offset + int64(n))
		}
		contentRange := fmt.Sprintf("bytes %d-%d/%s", offset, offset+int64(n)-1, total)
		if n == 0 {
			contentRange = "bytes */" + total
		}
		req, err := http.NewRequestWithContext(ctx, "PUT", session, bytes.NewReader(buffer[:n]))
		if err != nil {
			return backup.Result{}, ErrUnavailable
		}
		req.Header.Set("Content-Type", "application/zstd")
		req.Header.Set("Content-Range", contentRange)
		res, err = f.http.Do(req)
		if err != nil {
			return backup.Result{}, ErrUnavailable
		}
		if res.StatusCode == 200 || res.StatusCode == 201 {
			var file File
			err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&file)
			res.Body.Close()
			if err != nil || !final || !ID.MatchString(file.ID) {
				return backup.Result{}, ErrUnavailable
			}
			if sent != nil && n > 0 {
				sent(int64(n))
			}
			return backup.Result{FileID: file.ID, Bytes: offset + int64(n)}, nil
		}
		res.Body.Close()
		if res.StatusCode == 401 {
			return backup.Result{}, ErrReconnect
		}
		if res.StatusCode != 308 || final {
			return backup.Result{}, ErrUnavailable
		}
		// The server must acknowledge the entire chunk before the archive advances.
		if res.Header.Get("Range") != fmt.Sprintf("bytes=0-%d", offset+int64(n)-1) {
			return backup.Result{}, ErrUnavailable
		}
		if sent != nil {
			sent(int64(n))
		}
		offset += int64(n)
	}
}
func (f *Folder) Prune(ctx context.Context, e backup.Export, keep int) error {
	if keep <= 0 {
		return nil
	}
	if !ID.MatchString(f.ID) || !ID.MatchString(e.Namespace) || !ID.MatchString(e.ScheduleID) {
		return ErrUnavailable
	}
	files, err := f.files(ctx, "trashed=false and '"+f.ID+"' in parents and "+selector("angelcloud_schedule", e.ScheduleID)+" and "+selector("angelcloud_namespace", e.Namespace))
	if err != nil {
		return err
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Created == files[j].Created {
			return files[i].ID > files[j].ID
		}
		return files[i].Created > files[j].Created
	})
	for _, file := range files[min(keep, len(files)):] {
		if file.Properties["angelcloud_backup"] == e.ID {
			continue
		}
		if !ID.MatchString(file.ID) || file.Properties["angelcloud_schedule"] != e.ScheduleID || file.Properties["angelcloud_namespace"] != e.Namespace || file.Properties["angelcloud_backup"] == "" {
			return ErrUnavailable
		}
		res, err := f.request(ctx, "DELETE", f.api+"/files/"+url.PathEscape(file.ID), nil)
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode != 204 && res.StatusCode != 404 {
			return ErrUnavailable
		}
	}
	return nil
}
