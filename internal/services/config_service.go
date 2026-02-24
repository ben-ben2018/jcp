package services

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/run-bigpig/jcp/internal/embed"
	"github.com/run-bigpig/jcp/internal/models"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

// ConfigService 配置服务
type ConfigService struct {
	configPath    string
	watchlistPath string
	config        *models.AppConfig
	watchlist     []models.Stock
	mu            sync.RWMutex
}

// NewConfigService 创建配置服务
func NewConfigService(dataDir string) (*ConfigService, error) {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, err
	}

	cs := &ConfigService{
		configPath:    filepath.Join(dataDir, "config.json"),
		watchlistPath: filepath.Join(dataDir, "watchlist.json"),
	}

	if err := cs.loadConfig(); err != nil {
		return nil, err
	}
	if err := cs.loadWatchlist(); err != nil {
		return nil, err
	}

	return cs, nil
}

// loadConfig 加载配置
func (cs *ConfigService) loadConfig() error {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	data, err := os.ReadFile(cs.configPath)
	if os.IsNotExist(err) {
		cs.config = cs.defaultConfig()
		return cs.saveConfigLocked()
	}
	if err != nil {
		return err
	}

	var config models.AppConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return err
	}
	cs.config = &config
	return nil
}

// defaultConfig 默认配置
func (cs *ConfigService) defaultConfig() *models.AppConfig {
	return &models.AppConfig{
		Theme:       "military",
		AIConfigs:   []models.AIConfig{},
		DefaultAIID: "",
		Memory: models.MemoryConfig{
			Enabled:           true,
			MaxRecentRounds:   3,
			MaxKeyFacts:       20,
			MaxSummaryLength:  300,
			CompressThreshold: 5,
		},
	}
}

// saveConfigLocked 保存配置(需要已持有锁)
func (cs *ConfigService) saveConfigLocked() error {
	data, err := json.MarshalIndent(cs.config, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(cs.configPath, data, 0644)
}

// GetConfig 获取配置
func (cs *ConfigService) GetConfig() *models.AppConfig {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.config
}

// UpdateConfig 更新配置
func (cs *ConfigService) UpdateConfig(config *models.AppConfig) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.config = config
	return cs.saveConfigLocked()
}

// loadWatchlist 加载自选股列表
func (cs *ConfigService) loadWatchlist() error {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	data, err := os.ReadFile(cs.watchlistPath)
	if os.IsNotExist(err) {
		// 文件不存在时，初始化为空列表
		cs.watchlist = []models.Stock{}
		return cs.saveWatchlistLocked()
	}
	if err != nil {
		return err
	}

	var watchlist []models.Stock
	if err := json.Unmarshal(data, &watchlist); err != nil {
		return err
	}

	cs.watchlist = watchlist
	return nil
}

// saveWatchlistLocked 保存自选股(需要已持有锁)
func (cs *ConfigService) saveWatchlistLocked() error {
	data, err := json.MarshalIndent(cs.watchlist, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(cs.watchlistPath, data, 0644)
}

// GetWatchlist 获取自选股列表
func (cs *ConfigService) GetWatchlist() []models.Stock {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.watchlist
}

// AddToWatchlist 添加自选股
func (cs *ConfigService) AddToWatchlist(stock models.Stock) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	for _, s := range cs.watchlist {
		if s.Symbol == stock.Symbol {
			return nil
		}
	}
	cs.watchlist = append(cs.watchlist, stock)
	return cs.saveWatchlistLocked()
}

// RemoveFromWatchlist 移除自选股
func (cs *ConfigService) RemoveFromWatchlist(symbol string) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	for i, s := range cs.watchlist {
		if s.Symbol == symbol {
			cs.watchlist = append(cs.watchlist[:i], cs.watchlist[i+1:]...)
			return cs.saveWatchlistLocked()
		}
	}
	return nil
}

// 新浪 suggest 接口：返回 var suggestdata_xxx="record1;record2;...";
// 每条 record 为逗号分隔：完整代码,类型,短代码,完整代码,名称,,名称,99,1,,,
var sinaSuggestVarRegex = regexp.MustCompile(`var\s+suggestdata_\d+\s*=\s*"([^"]*)"`)

// stockBasicData stock_basic.json 的数据结构
type stockBasicData struct {
	Data struct {
		Fields []string        `json:"fields"`
		Items  [][]interface{} `json:"items"`
	} `json:"data"`
}

// StockSearchResult 股票搜索结果
type StockSearchResult struct {
	Symbol   string `json:"symbol"`
	Name     string `json:"name"`
	Industry string `json:"industry"`
	Market   string `json:"market"`
}

// searchStocksFromSina 调用新浪 suggest 接口搜索，失败返回 nil（调用方降级本地）
func searchStocksFromSina(keyword string, limit int) []StockSearchResult {
	if keyword == "" || limit <= 0 {
		return nil
	}
	reqURL := "https://suggest3.sinajs.cn/suggest/type=&key=" + url.QueryEscape(keyword) + "&name=suggestdata_" + strconv.FormatInt(time.Now().UnixNano()/1e6, 10)
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Get(reqURL)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	// 新浪接口返回 GBK，与 market_service 一致用 GBK 解码
	reader := transform.NewReader(resp.Body, simplifiedchinese.GBK.NewDecoder())
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil
	}
	subs := sinaSuggestVarRegex.FindStringSubmatch(string(body))
	if len(subs) != 2 {
		return nil
	}
	content := subs[1]
	if content == "" {
		return []StockSearchResult{}
	}
	var results []StockSearchResult
	for _, record := range strings.Split(content, ";") {
		record = strings.TrimSpace(record)
		if record == "" {
			continue
		}
		if len(results) >= limit {
			break
		}
		fields := strings.Split(record, ",")
		if len(fields) < 5 {
			continue
		}
		fullCode := strings.TrimSpace(fields[3])
		name := strings.TrimSpace(fields[4])
		if fullCode == "" || name == "" {
			continue
		}
		// 仅保留沪市/深市，过滤港股、美股等
		lower := strings.ToLower(fullCode)
		if !strings.HasPrefix(lower, "sh") && !strings.HasPrefix(lower, "sz") {
			continue
		}
		market := sinaSymbolToMarket(fullCode)
		results = append(results, StockSearchResult{
			Symbol:   fullCode,
			Name:     name,
			Industry: "",
			Market:   market,
		})
	}
	return results
}

func sinaSymbolToMarket(symbol string) string {
	lower := strings.ToLower(symbol)
	if strings.HasPrefix(lower, "sh") {
		return "上海"
	}
	if strings.HasPrefix(lower, "sz") {
		return "深圳"
	}
	if strings.HasPrefix(lower, "of") {
		return "场外"
	}
	// 港股、美股等无前缀或其它前缀，不填或可扩展
	return ""
}

// searchStocksLocal 使用嵌入的本地股票数据搜索（接口失败时降级）
func searchStocksLocal(keyword string, limit int) []StockSearchResult {
	if keyword == "" {
		return []StockSearchResult{}
	}
	keyword = strings.ToUpper(keyword)
	var basicData stockBasicData
	if err := json.Unmarshal(embed.StockBasicJSON, &basicData); err != nil {
		return []StockSearchResult{}
	}
	var symbolIdx, nameIdx, industryIdx, tsCodeIdx int = -1, -1, -1, -1
	for i, field := range basicData.Data.Fields {
		switch field {
		case "symbol":
			symbolIdx = i
		case "name":
			nameIdx = i
		case "industry":
			industryIdx = i
		case "ts_code":
			tsCodeIdx = i
		}
	}
	if symbolIdx < 0 || nameIdx < 0 {
		return []StockSearchResult{}
	}
	var results []StockSearchResult
	for _, item := range basicData.Data.Items {
		if len(results) >= limit {
			break
		}
		symbol, _ := item[symbolIdx].(string)
		name, _ := item[nameIdx].(string)
		upperSymbol := strings.ToUpper(symbol)
		upperName := strings.ToUpper(name)
		if !strings.Contains(upperSymbol, keyword) && !strings.Contains(upperName, keyword) {
			continue
		}
		var industry, market, fullSymbol string
		if industryIdx >= 0 && industryIdx < len(item) {
			industry, _ = item[industryIdx].(string)
		}
		if tsCodeIdx >= 0 && tsCodeIdx < len(item) {
			tsCode, _ := item[tsCodeIdx].(string)
			if strings.HasSuffix(tsCode, ".SH") {
				market = "上海"
				fullSymbol = "sh" + symbol
			} else if strings.HasSuffix(tsCode, ".SZ") {
				market = "深圳"
				fullSymbol = "sz" + symbol
			}
		}
		if fullSymbol == "" {
			fullSymbol = symbol
		}
		results = append(results, StockSearchResult{
			Symbol:   fullSymbol,
			Name:     name,
			Industry: industry,
			Market:   market,
		})
	}
	return results
}

// SearchStocks 搜索股票：优先新浪 suggest 接口，失败则降级为本地嵌入数据
func (cs *ConfigService) SearchStocks(keyword string, limit int) []StockSearchResult {
	if keyword == "" {
		return []StockSearchResult{}
	}
	if limit <= 0 {
		limit = 20
	}
	results := searchStocksFromSina(keyword, limit)
	if results != nil {
		return results
	}
	return searchStocksLocal(keyword, limit)
}
