package cloud139

import "context"

// FreeSpace reports account quota when the configured endpoint publishes it.
func (c *Client) FreeSpace(ctx context.Context) (int64, error) {
	quota, err := c.Quota(ctx)
	if err != nil || quota.Total <= 0 || quota.Free < 0 {
		return -1, err
	}
	return quota.Free, nil
}
