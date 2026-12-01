package ai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Models 使用当前服务地址和凭据获取可选模型，默认模型始终排在首位。
func (c *Client) Models(ctx context.Context) ([]string, error) {
	if err := c.ready(); err != nil {
		return nil, err
	}
	model := c.config.Model
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint.JoinPath("models").String(), nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("获取模型列表失败，请检查模型地址和网络连接")
	}
	defer resp.Body.Close()
	var defaults []string
	if model != "" {
		defaults = []string{model}
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		return defaults, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("获取模型列表失败，服务返回 HTTP %d", resp.StatusCode)
	}
	var result struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	reply := modelResponse{resp}
	if err := reply.decode(2<<20, &result); err != nil || result.Data == nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("模型列表数据无效")
	}
	ids := make([]string, 0, len(result.Data)+len(defaults))
	ids = append(ids, defaults...)
	for _, item := range result.Data {
		id := strings.TrimSpace(item.ID)
		if id != "" && id != model && len(id) <= 256 && strings.IndexFunc(id, unicode.IsControl) < 0 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids[len(defaults):])
	return slices.Compact(ids), nil
}
