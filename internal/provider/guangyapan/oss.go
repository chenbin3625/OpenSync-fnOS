package guangyapan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

const abortMultipartTimeout = 30 * time.Second

type aliyunOSSUploader struct {
	httpClient *http.Client
}

func newAliyunOSSUploader(httpClient *http.Client) ossUploader {
	return &aliyunOSSUploader{httpClient: httpClient}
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

	clientOptions := make([]oss.ClientOption, 0, 2)
	if creds.SessionToken != "" {
		clientOptions = append(clientOptions, oss.SecurityToken(creds.SessionToken))
	}
	if u.httpClient != nil {
		clientOptions = append(clientOptions, oss.HTTPClient(u.httpClient))
	}
	client, err := oss.New(endpoint, creds.AccessKeyID, creds.SecretAccessKey, clientOptions...)
	if err != nil {
		return fmt.Errorf("创建 OSS 客户端失败: %w", err)
	}
	bucket, err := client.Bucket(creds.BucketName)
	if err != nil {
		return fmt.Errorf("创建 OSS bucket 失败: %w", err)
	}

	partSize = resolveUploadPartSize(partSize, size)
	concurrency = effectiveUploadConcurrency(concurrency)

	if size <= partSize {
		if size > 0 && beforePart != nil {
			if err := beforePart(ctx, uploadPartInt(size)); err != nil {
				return fmt.Errorf("OSS 单次上传限速失败: %w", err)
			}
		}
		body := io.NewSectionReader(r, 0, size)
		if err := bucket.PutObject(
			objectPath,
			body,
			oss.ContentLength(size),
			oss.WithContext(ctx),
		); err != nil {
			return fmt.Errorf("OSS 上传对象失败: %w", err)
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

	imur, err := bucket.InitiateMultipartUpload(objectPath, oss.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("初始化 OSS 分片上传失败: %w", err)
	}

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
				part, err := bucket.UploadPart(
					imur,
					io.NewSectionReader(r, offset, length),
					length,
					index+1,
					oss.WithContext(uploadCtx),
				)
				if err != nil {
					fail(fmt.Errorf("OSS 上传分片 %d 失败: %w", index+1, err))
					return
				}
				parts[index] = part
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
		return errors.Join(uploadErr, abortOSSMultipart(bucket, imur))
	}

	if _, err := bucket.CompleteMultipartUpload(imur, parts, oss.WithContext(ctx)); err != nil {
		return errors.Join(
			fmt.Errorf("完成 OSS 分片上传失败: %w", err),
			abortOSSMultipart(bucket, imur),
		)
	}
	return nil
}

func abortOSSMultipart(bucket *oss.Bucket, imur oss.InitiateMultipartUploadResult) error {
	abortCtx, cancel := context.WithTimeout(context.Background(), abortMultipartTimeout)
	defer cancel()
	if err := bucket.AbortMultipartUpload(imur, oss.WithContext(abortCtx)); err != nil {
		return fmt.Errorf("取消 OSS 分片上传失败: %w", err)
	}
	return nil
}
