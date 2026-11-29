package net

import (
	"context"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alfg/openencoder/api/data"
	"github.com/alfg/openencoder/api/types"
	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
)

// S3Config describes a configuration for setting up S3.
type S3Config struct {
	Provider       string
	Endpoint       string
	AccessKey      string
	SecretKey      string
	Region         string
	InboundBucket  string
	OutboundBucket string
}

// S3 creates a new S3 instance.
type S3 struct {
	mu       sync.Mutex
	Progress progress
	Writer   *ProgressWriter
	Reader   *ProgressReader

	Config S3Config
}

type progress struct {
	quit     chan struct{}
	Progress float32
}

// NewS3 creates a new S3 instance.
func NewS3(config S3Config) *S3 {
	config.Endpoint = getEndpoint(config.Provider, config.Region)

	return &S3{
		Config: config,
	}
}

// setProgress stores the latest transfer percentage.
func (s *S3) setProgress(p float32) {
	s.mu.Lock()
	s.Progress.Progress = p
	s.mu.Unlock()
}

// GetProgress returns the latest transfer percentage.
func (s *S3) GetProgress() float32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Progress.Progress
}

// Download downloads source files from S3. The context aborts the transfer as
// soon as the job is cancelled or its execution is superseded.
func (s *S3) Download(ctx context.Context, job types.Job) error {
	log.Info("downloading from S3: ", job.Source)

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Open file for writing.
	file, err := os.Create(job.LocalSource)
	if err != nil {
		return err
	}

	// Create session and client.
	sess, err := session.NewSession(&aws.Config{
		Endpoint:    aws.String(s.Config.Endpoint),
		Region:      aws.String(s.Config.Region),
		Credentials: credentials.NewStaticCredentials(s.Config.AccessKey, s.Config.SecretKey, ""),
	})
	if err != nil {
		file.Close()
		return err
	}
	s3Client := s3.New(sess)
	downloader := s3manager.NewDownloader(sess)

	parsedURL, _ := url.Parse(job.Source)
	key := parsedURL.Path

	size, err := getFileSize(s3Client, s.Config.InboundBucket, key)
	if err != nil {
		file.Close()
		os.Remove(file.Name())
		return err
	}
	log.Println("starting download, size: ", byteCountDecimal(size))

	// Get object input details.
	s.mu.Lock()
	s.Writer = &ProgressWriter{writer: file, size: size, ctx: ctx}
	s.mu.Unlock()
	objInput := s3.GetObjectInput{
		Bucket: aws.String(s.Config.InboundBucket),
		Key:    aws.String(key),
	}

	// Download file to local.
	_, err = downloader.DownloadWithContext(ctx, s.Writer, &objInput)
	file.Close()
	if err != nil {
		log.Printf("download failed! deleting file: %s", file.Name())
		os.Remove(file.Name())
		return err
	}
	return ctx.Err()
}

// Upload uploads a file to S3. The context aborts the transfer as soon as the
// job is cancelled or its execution is superseded.
func (s *S3) Upload(ctx context.Context, job types.Job) error {
	log.Info("uploading files to S3: ", job.Destination)
	defer log.Info("upload complete")

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Get list of files in output dir.
	filelist := []string{}
	filepath.Walk(path.Dir(job.LocalSource)+"/dst", func(path string, f os.FileInfo, err error) error {
		if err != nil || f == nil || f.IsDir() {
			return nil
		}
		filelist = append(filelist, path)
		return nil
	})

	return s.uploadDir(ctx, filelist, job)
}

func (s *S3) uploadDir(ctx context.Context, filelist []string, job types.Job) error {
	for _, file := range filelist {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.uploadFile(ctx, file, job); err != nil {
			return err
		}
	}
	return nil
}

func (s *S3) uploadFile(ctx context.Context, path string, job types.Job) error {
	log.Info("uploading file to S3.", job.Destination)

	// Open source path file.
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	fileInfo, err := file.Stat()
	if err != nil {
		log.Println("upload error: ", err)
		return err
	}

	// Set key.
	parsedURL, _ := url.Parse(job.Destination)
	key := parsedURL.Path + filepath.Base(path)

	s.mu.Lock()
	s.Reader = &ProgressReader{
		fp:   file,
		size: fileInfo.Size(),
		ctx:  ctx,
	}
	s.mu.Unlock()

	sess, err := session.NewSession(&aws.Config{
		Endpoint:    aws.String(s.Config.Endpoint),
		Region:      aws.String(s.Config.Region),
		Credentials: credentials.NewStaticCredentials(s.Config.AccessKey, s.Config.SecretKey, ""),
	})
	if err != nil {
		return err
	}
	uploader := s3manager.NewUploader(sess, func(u *s3manager.Uploader) {
		u.PartSize = 5 * 1024 * 1024
		u.LeavePartsOnError = true
	})

	_, err = uploader.UploadWithContext(ctx, &s3manager.UploadInput{
		Body:   s.Reader,
		Bucket: aws.String(s.Config.OutboundBucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return err
	}
	return ctx.Err()
}

// S3ListFiles lists s3 objects for a given prefix.
func (s *S3) S3ListFiles(prefix string) (*s3.ListObjectsV2Output, error) {
	sess, err := session.NewSession(&aws.Config{
		Endpoint:    aws.String(s.Config.Endpoint),
		Region:      aws.String(s.Config.Region),
		Credentials: credentials.NewStaticCredentials(s.Config.AccessKey, s.Config.SecretKey, ""),
	})
	svc := s3.New(sess)

	resp, err := svc.ListObjectsV2(
		&s3.ListObjectsV2Input{
			Bucket:    aws.String(s.Config.InboundBucket),
			Delimiter: aws.String("/"),
			Prefix:    aws.String(prefix),
		},
	)
	return resp, err
}

// GetPresignedURL generates a presigned URL from S3.
func (s *S3) GetPresignedURL(job types.Job) (string, error) {
	sess, err := session.NewSession(&aws.Config{
		Endpoint:    aws.String(s.Config.Endpoint),
		Region:      aws.String(s.Config.Region),
		Credentials: credentials.NewStaticCredentials(s.Config.AccessKey, s.Config.SecretKey, ""),
	})
	if err != nil {
		return "", err
	}
	svc := s3.New(sess)

	parsedURL, _ := url.Parse(job.Source)
	key := parsedURL.Path

	objInput := s3.GetObjectInput{
		Bucket: aws.String(s.Config.InboundBucket),
		Key:    aws.String(key),
	}

	req, _ := svc.GetObjectRequest(&objInput)
	urlStr, err := req.Presign(PresignedDuration)

	return urlStr, err
}

func getEndpoint(provider, region string) string {
	if strings.ToUpper(provider) == types.Custom {
		db := data.New()
		endpoint, err := db.Settings.GetSetting(types.S3Endpoint)
		if err != nil {
			return ""
		}
		return endpoint.Value
	} else if strings.ToUpper(provider) == types.DigitalOceanSpaces {
		return EndpointDigitalOceanSpacesRegion(region)
	}
	return EndpointAmazonAWSRegion(region)
}

// progressReporter periodically invokes report with the current transfer
// percentage until stop is closed. It is used by the worker to persist progress
// for the execution that owns the job.
func progressReporter(stop <-chan struct{}, report func(float64), current func() float32) {
	ticker := time.NewTicker(ProgressInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if report != nil {
				report(float64(current()))
			}
		}
	}
}
