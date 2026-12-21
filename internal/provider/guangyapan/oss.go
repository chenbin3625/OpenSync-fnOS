package guangyapan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const abortMultipartTimeout = 30 * time.Second

type aliyunOSSUploader struct {
	httpClient *http.Client
	pacer      *provider.AdaptivePacer
}

func newAliyunOSSUploader(httpClient *http.Client, pacer *provider.AdaptivePacer) ossUploader {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	client := *httpClient
	baseTransport := client.Transport
	if baseTransport == nil {
		baseTransport = http.DefaultTransport
	}
	client.Transport = &ossRateLimitTransport{base: baseTransport, pacer: pacer}
	return &aliyunOSSUploader{httpClient: &client, pacer: pacer}
}

type ossRateLimitTransport struct {
	base  http.RoundTripper
	pacer *provider.AdaptivePacer
}

func (t *ossRateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, err
	}
	if resp == nil {
		return resp, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := provider.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		_ = resp.Body.Close()
		limited := &provider.RateLimitError{RetryAfter: retryAfter, Message: "OSS HTTP 429 请求被限频"}
		if t.pacer != nil {
			t.pacer.OnRateLimit(retryAfter)
		}
		return nil, limited
	}
	if t.pacer != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		t.pacer.OnSuccess()
	}
	return resp, nil
}

func (u *aliyunOSSUploader) Upload(
	ctx context.Context,
	creds ossCredentials,
	objectPath string,
	r io.ReaderAt,
	size, partSize int64,
	concurrency int,
	beforePart func(context.Context, int) error,
	progress func(int64),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		return errors.New("OSS 上传 reader 不能为空")
	}
	if size < 0 {
		return errors.New("OSS 上传需要已知文件大小")
	}
	if objectPath == "" {
		objectPath = creds.ObjectPath
	}
	if objectPath == "" {
		return errors.New("OSS 上传 objectPath 为空")
	}
	if creds.BucketName == "" {
		return errors.New("OSS 上传 bucket 为空")
	}
	endpoint, err := normalizeUploadEndpoint(creds.Endpoint, "", creds.BucketName)
	if err != nil {
		return err
	}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return errors.New("OSS 上传 STS 凭据不完整")
	}

	cfg := oss.LoadDefaultConfig().
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider(creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken)).
		WithEndpoint(endpoint).
		WithSignatureVersion(oss.SignatureVersionV1).
		WithRetryMaxAttempts(1)
	if u.httpClient != nil {
		cfg = cfg.WithHttpClient(u.httpClient)
	}
	client := oss.NewClient(cfg)

	partSize = resolveUploadPartSize(partSize, size)
	concurrency = effectiveUploadConcurrency(concurrency)

	if size <= partSize {
		if err := u.wait(ctx); err != nil {
			return err
		}
		if size > 0 && beforePart != nil {
			if err := beforePart(ctx, uploadPartInt(size)); err != nil {
				return fmt.Errorf("OSS 单次上传限速失败: %w", err)
			}
		}
		body := io.NewSectionReader(r, 0, size)
		if _, err := client.PutObject(ctx, &oss.PutObjectRequest{
			Bucket:        oss.Ptr(creds.BucketName),
			Key:           oss.Ptr(objectPath),
			Body:          body,
			ContentLength: oss.Ptr(size),
		}); err != nil {
			return fmt.Errorf("OSS 上传对象失败: %w", u.classifyError(err))
		}
		if size > 0 && progress != nil {
			progress(size)
		}
		return nil
	}

	partCount64 := size / partSize
	if size%partSize != 0 {
		partCount64++
	}
	if partCount64 > maxUploadParts {
		return fmt.Errorf("OSS 分片数量 %d 超过上限 %d", partCount64, maxUploadParts)
	}
	partCount := int(partCount64)

	if err := u.wait(ctx); err != nil {
		return err
	}
	initRes, err := client.InitiateMultipartUpload(ctx, &oss.InitiateMultipartUploadRequest{
		Bucket: oss.Ptr(creds.BucketName),
		Key:    oss.Ptr(objectPath),
	})
	if err != nil {
		return fmt.Errorf("初始化 OSS 分片上传失败: %w", u.classifyError(err))
	}
	if initRes == nil || initRes.UploadId == nil || *initRes.UploadId == "" {
		return errors.New("初始化 OSS 分片上传失败: 响应缺少 UploadId")
	}
	uploadID := *initRes.UploadId

	uploadCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	parts := make([]oss.UploadPart, partCount)
	jobs := make(chan int, concurrency)
	var (
		wg        sync.WaitGroup
		errOnce   sync.Once
		uploadErr error
	)
	fail := func(err error) {
		errOnce.Do(func() {
			uploadErr = err
			cancel()
		})
	}

	for worker := 0; worker < concurrency; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				if uploadCtx.Err() != nil {
					return
				}
				offset := int64(index) * partSize
				length := partSize
				if remaining := size - offset; length > remaining {
					length = remaining
				}
				if beforePart != nil {
					if err := beforePart(uploadCtx, uploadPartInt(length)); err != nil {
						fail(fmt.Errorf("OSS 分片 %d 限速失败: %w", index+1, err))
						return
					}
				}
				if err := u.wait(uploadCtx); err != nil {
					fail(fmt.Errorf("OSS 分片 %d 限速失败: %w", index+1, err))
					return
				}
				partRes, err := client.UploadPart(uploadCtx, &oss.UploadPartRequest{
					Bucket:        oss.Ptr(creds.BucketName),
					Key:           oss.Ptr(objectPath),
					UploadId:      oss.Ptr(uploadID),
					PartNumber:    int32(index + 1),
					Body:          io.NewSectionReader(r, offset, length),
					ContentLength: oss.Ptr(length),
				})
				if err != nil {
					fail(fmt.Errorf("OSS 上传分片 %d 失败: %w", index+1, u.classifyError(err)))
					return
				}
				if partRes == nil {
					fail(fmt.Errorf("OSS 上传分片 %d 失败: 响应为空", index+1))
					return
				}
				parts[index] = oss.UploadPart{
					PartNumber: int32(index + 1),
					ETag:       partRes.ETag,
				}
				if progress != nil {
					progress(length)
				}
			}
		}()
	}

feed:
	for index := 0; index < partCount; index++ {
		select {
		case jobs <- index:
		case <-uploadCtx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()

	if uploadErr == nil {
		uploadErr = uploadCtx.Err()
	}
	if uploadErr != nil {
		return errors.Join(uploadErr, abortOSSMultipart(client, creds.BucketName, objectPath, uploadID, u.pacer))
	}

	if err := u.wait(ctx); err != nil {
		return errors.Join(err, abortOSSMultipart(client, creds.BucketName, objectPath, uploadID, u.pacer))
	}
	if _, err := client.CompleteMultipartUpload(ctx, &oss.CompleteMultipartUploadRequest{
		Bucket:   oss.Ptr(creds.BucketName),
		Key:      oss.Ptr(objectPath),
		UploadId: oss.Ptr(uploadID),
		CompleteMultipartUpload: &oss.CompleteMultipartUpload{
			Parts: parts,
		},
	}); err != nil {
		return errors.Join(
			fmt.Errorf("完成 OSS 分片上传失败: %w", u.classifyError(err)),
			abortOSSMultipart(client, creds.BucketName, objectPath, uploadID, u.pacer),
		)
	}
	return nil
}

func (u *aliyunOSSUploader) wait(ctx context.Context) error {
	if u == nil || u.pacer == nil {
		return nil
	}
	return u.pacer.Wait(ctx)
}

func (u *aliyunOSSUploader) classifyError(err error) error {
	if err == nil || errors.Is(err, provider.ErrRateLimited) {
		return err
	}
	status := 0
	var serviceErr *oss.ServiceError
	if errors.As(err, &serviceErr) && serviceErr != nil {
		status = serviceErr.StatusCode
	}
	if status == 0 {
		var httpStatusErr interface{ HttpStatusCode() int }
		if errors.As(err, &httpStatusErr) {
			status = httpStatusErr.HttpStatusCode()
		}
	}
	if status == 0 {
		var statusErr interface{ Got() int }
		if errors.As(err, &statusErr) {
			status = statusErr.Got()
		}
	}
	if status != http.StatusTooManyRequests {
		return err
	}
	if u != nil && u.pacer != nil {
		u.pacer.OnRateLimit(0)
	}
	return &provider.RateLimitError{Message: "OSS HTTP 429 请求被限频"}
}

func abortOSSMultipart(client *oss.Client, bucket, objectPath, uploadID string, pacer *provider.AdaptivePacer) error {
	abortCtx, cancel := context.WithTimeout(context.Background(), abortMultipartTimeout)
	defer cancel()
	if pacer != nil {
		if err := pacer.Wait(abortCtx); err != nil {
			return err
		}
	}
	if _, err := client.AbortMultipartUpload(abortCtx, &oss.AbortMultipartUploadRequest{
		Bucket:   oss.Ptr(bucket),
		Key:      oss.Ptr(objectPath),
		UploadId: oss.Ptr(uploadID),
	}); err != nil {
		return fmt.Errorf("取消 OSS 分片上传失败: %w", err)
	}
	return nil
}
