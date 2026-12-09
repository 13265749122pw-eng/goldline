package scalp

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config is config/scalp.yaml.
type Config struct {
	// Symbols are the contracts traded, each on its own (its own signals,
	// position and daily stop count). Symbol (one contract) is still accepted.
	Symbols []string `yaml:"symbols"`
	Symbol  string   `yaml:"symbol"`
	// MaxPositions caps the positions open at once, all symbols together
	// (0: no cap); a signal beyond it is skipped
	MaxPositions int `yaml:"max_positions"`
	// PositionLog prints the open positions this often (0: never)
	PositionLog time.Duration `yaml:"position_log"`
	// OrderUSDT is the value of every entry in USDT (quantity = this / price,
	// rounded down to the contract's step)
	OrderUSDT float64 `yaml:"order_usdt"`
	// Leverage is set on the symbol at start; 0 leaves it as it is
	Leverage int `yaml:"leverage"`
	// OrderPrefix starts the client ids of the program's orders; instances on
	// one account need different prefixes
	OrderPrefix string `yaml:"order_prefix"`
	// TPOrder is "limit" (a reduce-only limit order resting in the book: maker
	// fee) or "market" (TAKE_PROFIT_MARKET: taker fee)
	TPOrder string `yaml:"tp_order"`

	Interval      string `yaml:"interval"`       // signal interval [InpTF]
	TrendInterval string `yaml:"trend_interval"` // trend EMA interval [lt_ema_tf]
	History       int    `yaml:"history"`        // signal bars loaded from REST at start (the trend bars follow)
	BarLog        bool   `yaml:"bar_log"`        // a status line at every signal bar close

	EMAPeriod       int     `yaml:"ema_period"`
	RSIPeriod       int     `yaml:"rsi_period"`
	RSIBuyBelow     float64 `yaml:"rsi_buy_below"`
	RSISellAbove    float64 `yaml:"rsi_sell_above"`
	RSIReturnBuffer float64 `yaml:"rsi_return_buffer"`

	TrendFilter    bool    `yaml:"trend_filter"`
	TrendEMAPeriod int     `yaml:"trend_ema_period"`
	TrendSlopeBars int     `yaml:"trend_slope_bars"`
	FlatEps        float64 `yaml:"flat_eps"`

	ATRStop bool    `yaml:"atr_stop"`
	SLFrac  float64 `yaml:"sl_frac"`
	TPFrac  float64 `yaml:"tp_frac"`
	// TPPriceFrac > 0: take profit distance = price × this (tp_frac is then unused)
	TPPriceFrac float64 `yaml:"tp_price_frac"`
	ATRPeriod   int     `yaml:"atr_period"`
	ATRMinFrac  float64 `yaml:"atr_min_frac"`
	ATRMaxFrac  float64 `yaml:"atr_max_frac"`

	ADXPeriod      int     `yaml:"adx_period"`
	ADXWilder      bool    `yaml:"adx_wilder"`
	ADXMax         float64 `yaml:"adx_max"`
	DIMax          float64 `yaml:"di_max"`
	ADXDirectional bool    `yaml:"adx_directional"`

	MaxSLPerDay  int           `yaml:"max_sl_per_day"`
	MinGap       time.Duration `yaml:"min_gap"`
	MaxHold      time.Duration `yaml:"max_hold"`
	ServerOffset time.Duration `yaml:"server_utc_offset"`

	Fees struct {
		Taker    float64 `yaml:"taker"`
		Maker    float64 `yaml:"maker"`
		Slippage float64 `yaml:"slippage"`
	} `yaml:"fees"`

	StateFile string `yaml:"state_file"`

	Binance struct {
		REST         string `yaml:"rest"`
		WS           string `yaml:"ws"`
		EnvFile      string `yaml:"env_file"`
		APIKeyEnv    string `yaml:"api_key_env"`
		APISecretEnv string `yaml:"api_secret_env"`
	} `yaml:"binance"`
}

func DefaultConfig() Config {
	p := DefaultParams()
	c := Config{
		OrderUSDT: 1000, PositionLog: time.Minute, OrderPrefix: "sc", TPOrder: "limit",
		Interval: "1m", TrendInterval: "15m", History: 1000, BarLog: true,
		EMAPeriod: p.EMAPeriod, RSIPeriod: p.RSIPeriod, RSIBuyBelow: p.RSIBuyBelow, RSISellAbove: p.RSISellAbove,
		RSIReturnBuffer: p.RSIReturnBuffer,
		TrendFilter:     p.TrendFilter, TrendEMAPeriod: p.TrendEMAPeriod, TrendSlopeBars: p.TrendSlopeBars, FlatEps: p.FlatEps,
		ATRStop: p.ATRStop, SLFrac: p.SLFrac, TPFrac: p.TPFrac, TPPriceFrac: p.TPPriceFrac, ATRPeriod: p.ATRPeriod,
		ATRMinFrac: p.ATRMinFrac, ATRMaxFrac: p.ATRMaxFrac,
		ADXPeriod: p.ADXPeriod, ADXWilder: p.ADXWilder, ADXMax: p.ADXMax, DIMax: p.DIMax,
		MaxSLPerDay: p.MaxSLPerDay, MinGap: p.MinGap, MaxHold: p.MaxHold,
		ServerOffset: p.ServerOffset,
		StateFile:    "var/scalp-state.json",
	}
	c.Fees.Taker, c.Fees.Maker = 0.0005, 0.0002
	c.Binance.REST = "https://demo-fapi.binance.com"
	c.Binance.WS = "wss://fstream.binancefuture.com/market"
	c.Binance.EnvFile = ".env.local"
	c.Binance.APIKeyEnv, c.Binance.APISecretEnv = "BINANCE_API_KEY", "BINANCE_API_SECRET"
	return c
}

// Params are the strategy parameters of the config.
func (c Config) Params() Params {
	return Params{
		EMAPeriod: c.EMAPeriod, RSIPeriod: c.RSIPeriod, RSIBuyBelow: c.RSIBuyBelow, RSISellAbove: c.RSISellAbove,
		RSIReturnBuffer: c.RSIReturnBuffer,
		TrendFilter:     c.TrendFilter, TrendEMAPeriod: c.TrendEMAPeriod, TrendSlopeBars: c.TrendSlopeBars, FlatEps: c.FlatEps,
		ATRStop: c.ATRStop, SLFrac: c.SLFrac, TPFrac: c.TPFrac, TPPriceFrac: c.TPPriceFrac, ATRPeriod: c.ATRPeriod,
		ATRMinFrac: c.ATRMinFrac, ATRMaxFrac: c.ATRMaxFrac,
		ADXPeriod: c.ADXPeriod, ADXWilder: c.ADXWilder, ADXMax: c.ADXMax, DIMax: c.DIMax, ADXDirectional: c.ADXDirectional,
		MaxSLPerDay: c.MaxSLPerDay, MinGap: c.MinGap, MaxHold: c.MaxHold,
		ServerOffset: c.ServerOffset,
	}
}

// Costs are the backtest costs of the config.
func (c Config) Costs() Costs {
	return Costs{Taker: c.Fees.Taker, Maker: c.Fees.Maker, TPLimit: c.TPOrder == "limit", Slippage: c.Fees.Slippage}
}

var prefixRe = regexp.MustCompile(`^[a-z0-9]{1,4}$`)

// EnvVarName matches an environment variable name (not a key pasted by mistake).
var EnvVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func LoadConfig(path string) (Config, error) {
	c := DefaultConfig()
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if len(c.Symbols) == 0 {
		c.Symbols = []string{c.Symbol}
	}
	seen := map[string]bool{}
	var syms []string
	for _, s := range c.Symbols {
		s = strings.ToUpper(strings.TrimSpace(s))
		if s != "" && !seen[s] {
			seen[s] = true
			syms = append(syms, s)
		}
	}
	c.Symbols, c.Symbol = syms, ""
	return c, c.Validate()
}

func (c Config) Validate() error {
	switch {
	case len(c.Symbols) == 0:
		return fmt.Errorf("symbols is empty")
	case c.MaxPositions < 0 || c.PositionLog < 0:
		return fmt.Errorf("max_positions and position_log must not be negative")
	case c.OrderUSDT <= 0:
		return fmt.Errorf("order_usdt must be positive")
	case !prefixRe.MatchString(c.OrderPrefix):
		return fmt.Errorf("order_prefix must be 1-4 lowercase letters or digits")
	case c.TPOrder != "limit" && c.TPOrder != "market":
		return fmt.Errorf("tp_order must be limit or market")
	case c.History < 100 || c.History > 1500:
		return fmt.Errorf("history must be within 100..1500")
	case c.Fees.Taker < 0 || c.Fees.Maker < 0 || c.Fees.Slippage < 0:
		return fmt.Errorf("fees must not be negative")
	case c.Leverage < 0:
		return fmt.Errorf("leverage must not be negative")
	}
	return c.Params().Validate()
}

// LoadEnvFile sets the KEY=VALUE lines of path that are not already set in the
// environment. A missing file is not an error.
func LoadEnvFile(path string) error {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	return sc.Err()
}
