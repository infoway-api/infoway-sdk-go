package infoway

import (
	"context"
	"strings"
)

// Archive downloads monthly candlestick ZIP links.
type Archive struct {
	http *httpClient
}

// Download requests POST /kline/archive/download.
// market is a lowercase archive code. klineType is 1–7. months are yyyyMM.
func (a *Archive) Download(ctx context.Context, market string, klineType int, months []string) (any, error) {
	if klineType < 1 || klineType > 7 {
		return nil, OfRest(int(RestParamError), "Param error：klineType", "")
	}
	code := strings.ToLower(strings.TrimSpace(market))
	if !ValidArchiveMarket(code) {
		return nil, OfRest(int(RestParamError), "Param error：market", "")
	}
	yyyyMM := make([]string, 0, len(months))
	seen := map[string]struct{}{}
	for _, month := range months {
		token := strings.TrimSpace(month)
		if token == "" {
			continue
		}
		if _, ok := seen[token]; ok {
			continue
		}
		seen[token] = struct{}{}
		yyyyMM = append(yyyyMM, token)
	}
	if len(yyyyMM) == 0 {
		return nil, OfRest(int(RestParamLost), "Param lost：yyyyMM", "")
	}
	return a.http.post(ctx, "/kline/archive/download", map[string]any{
		"market":    code,
		"klineType": klineType,
		"yyyyMM":    yyyyMM,
	})
}
