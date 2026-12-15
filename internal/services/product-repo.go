package services

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/config"
	"zohoclient/internal/lib/sl"
)

// productRepoClient bounds each lookup, so a hung repository cannot stall the product fill.
var productRepoClient = &http.Client{Timeout: 15 * time.Second}

type ProductRepo struct {
	login    string
	password string
	// productUrl is the repository's product endpoint. siteCode, when set, is sent as the "site"
	// query parameter: the repository holds one Zoho product id per site, and without the
	// parameter it answers with the default site's ids.
	productUrl string
	siteCode   string
	log        *slog.Logger
}

func NewProductRepo(conf *config.Config, log *slog.Logger) (*ProductRepo, error) {
	service := &ProductRepo{
		login:      conf.ProdRepo.Login,
		password:   conf.ProdRepo.Password,
		productUrl: conf.ProdRepo.ProdUrl,
		siteCode:   conf.ProdRepo.SiteCode,
		log:        log.With(sl.Module("product-repo")),
	}

	return service, nil
}

func (p *ProductRepo) getBase64Auth() string {
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%s:%s", p.login, p.password)))
}

func (p *ProductRepo) GetProductZohoID(productUID string) (string, error) {
	if productUID == "" {
		return "", fmt.Errorf("product UID is empty")
	}

	fullURL, err := buildURL(p.productUrl, productUID)
	if err != nil {
		return "", err
	}

	// GET /bot/product/{uid}?site={site_code}. The parameter is optional: without it the
	// repository answers with the default site's ids, which is what an unconfigured deployment
	// relied on before per-site ids existed.
	if p.siteCode != "" {
		u, parseErr := url.Parse(fullURL)
		if parseErr != nil {
			return "", fmt.Errorf("parse product url: %w", parseErr)
		}
		q := u.Query()
		q.Set("site", p.siteCode)
		u.RawQuery = q.Encode()
		fullURL = u.String()
	}

	req, err := http.NewRequest(http.MethodGet, fullURL, nil)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Authorization", fmt.Sprintf("Basic %s", p.getBase64Auth()))

	resp, err := productRepoClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("send request: %w", err)
	}
	defer func(Body io.ReadCloser) {
		_ = Body.Close()
	}(resp.Body)

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}

	var apiResp entity.ProductResponse
	if err = json.Unmarshal(bodyBytes, &apiResp); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	if !apiResp.Success {
		return "", fmt.Errorf("%w: %s", entity.ErrProductNotInRepo, apiResp.Message)
	}
	if apiResp.Data.Id == "" {
		return "", entity.ErrProductNotInRepo
	}

	return apiResp.Data.Id, nil
}
