package api

// BackupDestination carries only the provider selected by the backend. Future
// providers add a typed field; archives and scheduler state remain provider-neutral.
type BackupDestination struct {
	GoogleDrive *GoogleDriveDestination `json:"google_drive,omitempty"`
}
type GoogleDriveDestination struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
	FolderID     string `json:"folder_id"`
}
type VolumeBackup struct {
	ID          string            `json:"id"`
	ScheduleID  string            `json:"schedule_id"`
	Filename    string            `json:"filename"`
	KeepLast    int               `json:"keep_last"`
	Destination BackupDestination `json:"destination"`
}
type VolumeBackupStatus struct {
	Status string `json:"status"`
	FileID string `json:"file_id,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	Error  string `json:"error,omitempty"`
	// Archived is the uncompressed file bytes the current attempt has archived.
	Archived int64 `json:"archived,omitempty"`
}
