package net

import (
	"context"
	"errors"

	"github.com/alfg/openencoder/api/data"
	"github.com/alfg/openencoder/api/types"
)

// Download downloads a job source based on the driver setting.
//
// The context aborts the download when the job is cancelled or its execution is
// superseded. Progress is reported through report (may be nil).
func Download(ctx context.Context, job types.Job, report func(float64)) error {
	db := data.New()
	setting, err := db.Settings.GetSetting(types.StorageDriver)
	if err != nil {
		return err
	}
	driver := setting.Value

	if driver == "s3" {
		return s3Download(ctx, job, report)
	} else if driver == "ftp" {
		return ftpDownload(ctx, job, report)
	}
	return errors.New("no driver set")
}

// GetPresignedURL gets a presigned URL from S3.
func GetPresignedURL(job types.Job) (string, error) {
	db := data.New()
	settings := db.Settings.GetSettings()

	config := S3Config{
		AccessKey:      types.GetSetting(types.S3AccessKey, settings),
		SecretKey:      types.GetSetting(types.S3SecretKey, settings),
		Provider:       types.GetSetting(types.S3Provider, settings),
		Region:         types.GetSetting(types.S3OutboundBucketRegion, settings),
		InboundBucket:  types.GetSetting(types.S3InboundBucket, settings),
		OutboundBucket: types.GetSetting(types.S3OutboundBucket, settings),
	}
	s3 := NewS3(config)
	str, err := s3.GetPresignedURL(job)
	if err != nil {
		return str, err
	}
	return str, nil
}

// S3Download downloads a job source from S3.
func s3Download(ctx context.Context, job types.Job, report func(float64)) error {
	db := data.New()
	settings := db.Settings.GetSettings()

	config := S3Config{
		AccessKey:      types.GetSetting(types.S3AccessKey, settings),
		SecretKey:      types.GetSetting(types.S3SecretKey, settings),
		Provider:       types.GetSetting(types.S3Provider, settings),
		Region:         types.GetSetting(types.S3OutboundBucketRegion, settings),
		InboundBucket:  types.GetSetting(types.S3InboundBucket, settings),
		OutboundBucket: types.GetSetting(types.S3OutboundBucket, settings),
	}
	s3 := NewS3(config)

	// Report progress while the transfer runs.
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		progressReporter(stop, report, s3.GetProgress)
	}()

	err := s3.Download(ctx, job)

	close(stop)
	<-done
	return err
}

// FTPDownload downloads a job source over FTP.
func ftpDownload(ctx context.Context, job types.Job, report func(float64)) error {
	db := data.New()
	settings := db.Settings.GetSettings()

	addr := types.GetSetting(types.FTPAddr, settings)
	user := types.GetSetting(types.FTPUsername, settings)
	pass := types.GetSetting(types.FTPPassword, settings)

	f := NewFTP(addr, user, pass)
	return f.Download(ctx, job, report)
}
