package trader

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"goldline/data"
	"goldline/strategy"
)

// Config is the YAML configuration of the swing trader (see config/swing.yaml).
type Config struct {
	// Strategy is "swing" (swing breakout, after the MT5 EA), "chan" (third
	// buy/sell points of Chan theory, see the chan section) or "meanrev"
	// (range mean reversion with maker orders, see the meanrev section)
	Strategy string `yaml:"strategy"`

	Symbols []string `yaml:"symbols"`
	// AllSymbols trades every USDT perpetual that is TRADING (Symbols is then
	// ignored), except ExcludeSymbols.
	AllSymbols     bool     `yaml:"all_symbols"`
	ExcludeSymbols []string `yaml:"exclude_symbols"`
	// BarLog is "all" (a status line per symbol at each bar close) or
	// "summary" (one line, plus the symbols with a position).
	BarLog string `yaml:"bar_log"`

	OrderUSDT float64 `yaml:"order_usdt"` // value of every entry, in USDT, for all symbols
	// RiskUSDT > 0 sizes every entry so that its stop loses about this much:
	// value = risk_usdt / stop distance, at most order_usdt
	RiskUSDT float64 `yaml:"risk_usdt"`
	// OrderPrefix starts the client ids of the program's orders ("gl" gives
	// gle-/gls-/glt-/glc-). Instances on one account need different prefixes,
	// or each takes the other's orders for its own.
	OrderPrefix string `yaml:"order_prefix"`
	Leverage    int    `yaml:"leverage"` // set on every symbol at start; 0 leaves it as it is
	// MaxAlgoOrders is Binance's cap on the account's open conditional orders
	MaxAlgoOrders int `yaml:"max_algo_orders"`

	Interval string `yaml:"interval"` // trading interval, e.g. 30m
	History  int    `yaml:"history"`  // bars loaded from REST at start

	Frames       int     `yaml:"frames"`
	StopLoss     float64 `yaml:"stop_loss"`
	TakeProfit   float64 `yaml:"take_profit"`   // 0: no take profit
	TrailingMult float64 `yaml:"trailing_mult"` // 0: the stop does not trail
	OncePerPivot bool    `yaml:"once_per_pivot"`
	// the stop order on the exchange is moved once the trailing stop has gained
	// TrailStep (a fraction of the price), at most every TrailInterval
	TrailStep     float64       `yaml:"trail_step"`
	TrailInterval time.Duration `yaml:"trail_interval"`
	Long          bool          `yaml:"long"`
	Short         bool          `yaml:"short"`

	ATR struct {
		Period int     `yaml:"period"`
		MinPct float64 `yaml:"min_pct"`
		MaxPct float64 `yaml:"max_pct"`
	} `yaml:"atr"`

	EMA struct {
		Enabled   bool    `yaml:"enabled"`
		Interval  string  `yaml:"interval"`
		Period    int     `yaml:"period"`
		SlopeBars int     `yaml:"slope_bars"`
		FlatEps   float64 `yaml:"flat_eps"`
	} `yaml:"ema"`

	// Rest is a daily window (UTC, "HH:MM") without new entries; open
	// positions are still managed. Equal or empty values disable it.
	// Chan are the parameters of strategy: chan
	Chan struct {
		MinGap     int     `yaml:"min_gap"`
		StopBuffer float64 `yaml:"stop_buffer"`
		MinStop    float64 `yaml:"min_stop"`
		MaxStop    float64 `yaml:"max_stop"`
		Trend      bool    `yaml:"trend"`
		FixedStop  bool    `yaml:"fixed_stop"`
	} `yaml:"chan"`

	// MeanRev are the parameters of strategy: meanrev
	MeanRev MeanRevConfig `yaml:"meanrev"`

	Rest struct {
		Start string `yaml:"start"`
		End   string `yaml:"end"`
	} `yaml:"rest"`

	StateFile string `yaml:"state_file"`

	// PositionLog prints the positions and their PnL this often; 0 disables it
	PositionLog time.Duration `yaml:"position_log"`

	Binance struct {
		REST string `yaml:"rest"`
		WS   string `yaml:"ws"`
		// UserWS is the private WebSocket base of the user data stream; empty
		// means WS with /market replaced by /private
		UserWS       string `yaml:"user_ws"`
		EnvFile      string `yaml:"env_file"`
		APIKeyEnv    string `yaml:"api_key_env"`
		APISecretEnv string `yaml:"api_secret_env"`
	} `yaml:"binance"`
}

// MeanRevConfig is the meanrev section: the strategy's parameters (see
// strategy.MeanRevParams) and the portfolio limits the trader applies.
type MeanRevConfig struct {
	BBPeriod     int           `yaml:"bb_period"`
	BBMult       float64       `yaml:"bb_mult"`
	ADXPeriod    int           `yaml:"adx_period"`
	ADXMax       float64       `yaml:"adx_max"`
	ADXRiseBars  int           `yaml:"adx_rise_bars"`
	ADXRise      float64       `yaml:"adx_rise"`
	ERPeriod     int           `yaml:"er_period"`
	ERMax        float64       `yaml:"er_max"`
	HTFADXMax    float64       `yaml:"htf_adx_max"`
	BWLookback   int           `yaml:"bw_lookback"`
	BWMinPct     float64       `yaml:"bw_min_pct"`
	BWExpandBars int           `yaml:"bw_expand_bars"`
	BWExpandMax  float64       `yaml:"bw_expand_max"`
	VolZMax      float64       `yaml:"vol_z_max"`
	KnifeATR     float64       `yaml:"knife_atr"`
	FundingAvoid time.Duration `yaml:"funding_avoid"`
	CooldownBars int           `yaml:"cooldown_bars"`
	VWAP         bool          `yaml:"vwap"`
	VWAPMult     float64       `yaml:"vwap_mult"`
	EntryOffset  float64       `yaml:"entry_offset"`
	MinEdge      float64       `yaml:"min_edge"`
	StopATR      float64       `yaml:"stop_atr"`
	MinTP        float64       `yaml:"min_tp"`
	MaxHoldBars  int           `yaml:"max_hold_bars"`
	ExitADX      float64       `yaml:"exit_adx"`
	ExitSigma    float64       `yaml:"exit_sigma"`

	// MaxPerSide caps the long (and the short) positions plus resting
	// entries across all symbols: altcoins fall together, so many buy
	// limits fill at once in a crash
	MaxPerSide int `yaml:"max_per_side"`
	// BTCSymbol must be in symbols; when it moves more than BTCMove over
	// BTCBars bars (or within the current bar), no buy is placed while it
	// falls and no sell while it rises. Empty disables the filter.
	BTCSymbol string  `yaml:"btc_symbol"`
	BTCMove   float64 `yaml:"btc_move"`
	BTCBars   int     `yaml:"btc_bars"`
	// DailyMaxLosses losing exits in a UTC day stop new entries until the
	// next day; 0 disables it
	DailyMaxLosses int `yaml:"daily_max_losses"`
	// MaxTickPct skips symbols whose price step is coarser than this
	// fraction of the price; 0 disables it
	MaxTickPct float64 `yaml:"max_tick_pct"`
}

func (m MeanRevConfig) params() strategy.MeanRevParams {
	return strategy.MeanRevParams{
		BBPeriod: m.BBPeriod, BBMult: m.BBMult,
		ADXPeriod: m.ADXPeriod, ADXMax: m.ADXMax, ADXRiseBars: m.ADXRiseBars, ADXRise: m.ADXRise,
		ERPeriod: m.ERPeriod, ERMax: m.ERMax, HTFADXMax: m.HTFADXMax,
		BWLookback: m.BWLookback, BWMinPct: m.BWMinPct, BWExpandBars: m.BWExpandBars, BWExpandMax: m.BWExpandMax,
		VolZMax: m.VolZMax, KnifeATR: m.KnifeATR, FundingAvoid: m.FundingAvoid, CooldownBars: m.CooldownBars,
		VWAP: m.VWAP, VWAPMult: m.VWAPMult, EntryOffset: m.EntryOffset, MinEdge: m.MinEdge,
		StopATR: m.StopATR, MinTP: m.MinTP, MaxHoldBars: m.MaxHoldBars, ExitADX: m.ExitADX, ExitSigma: m.ExitSigma,
	}
}

func defaultMeanRevConfig() MeanRevConfig {
	p := strategy.DefaultMeanRevParams()
	return MeanRevConfig{
		BBPeriod: p.BBPeriod, BBMult: p.BBMult,
		ADXPeriod: p.ADXPeriod, ADXMax: p.ADXMax, ADXRiseBars: p.ADXRiseBars, ADXRise: p.ADXRise,
		ERPeriod: p.ERPeriod, ERMax: p.ERMax, HTFADXMax: p.HTFADXMax,
		BWLookback: p.BWLookback, BWMinPct: p.BWMinPct, BWExpandBars: p.BWExpandBars, BWExpandMax: p.BWExpandMax,
		VolZMax: p.VolZMax, KnifeATR: p.KnifeATR, FundingAvoid: p.FundingAvoid, CooldownBars: p.CooldownBars,
		VWAP: p.VWAP, VWAPMult: p.VWAPMult, EntryOffset: p.EntryOffset, MinEdge: p.MinEdge,
		StopATR: p.StopATR, MinTP: p.MinTP, MaxHoldBars: p.MaxHoldBars, ExitADX: p.ExitADX, ExitSigma: p.ExitSigma,
		MaxPerSide: 5, BTCSymbol: "BTCUSDT", BTCMove: 0.005, BTCBars: 3, DailyMaxLosses: 5, MaxTickPct: 0.0003,
	}
}

func defaultConfig() Config {
	p := strategy.DefaultSwingParams()
	var c Config
	c.Strategy = "swing"
	c.OrderUSDT = 100
	c.OrderPrefix = "gl"
	cp := p.Chan
	c.MeanRev = defaultMeanRevConfig()
	c.Chan.MinGap, c.Chan.StopBuffer, c.Chan.MinStop, c.Chan.MaxStop, c.Chan.Trend = cp.MinGap, cp.StopBuffer, cp.MinStop, cp.MaxStop, cp.Trend
	c.MaxAlgoOrders = 100
	c.BarLog = "all"
	c.Interval = "30m"
	c.History = 500
	c.Frames, c.StopLoss, c.TrailingMult = p.Frames, p.StopLoss, p.TrailingMult
	c.OncePerPivot, c.Long, c.Short = p.OncePerPivot, p.Long, p.Short
	c.TrailStep, c.TrailInterval = 0.0002, 2*time.Second
	c.ATR.Period, c.ATR.MinPct, c.ATR.MaxPct = p.ATRPeriod, p.ATRMinPct, p.ATRMaxPct
	c.EMA.Enabled, c.EMA.Interval, c.EMA.Period = p.UseEMA, "1h", p.EMAPeriod
	c.EMA.SlopeBars, c.EMA.FlatEps = p.SlopeBars, p.FlatEps
	c.StateFile = "var/swing-state.json"
	c.PositionLog = 5 * time.Second
	c.Binance.APIKeyEnv, c.Binance.APISecretEnv = "BINANCE_API_KEY", "BINANCE_API_SECRET"
	return c
}

// LoadConfig reads path; missing fields keep their defaults.
func LoadConfig(path string) (Config, error) {
	c := defaultConfig()
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	for i, s := range c.Symbols {
		c.Symbols[i] = strings.ToUpper(strings.TrimSpace(s))
	}
	for i, s := range c.ExcludeSymbols {
		c.ExcludeSymbols[i] = strings.ToUpper(strings.TrimSpace(s))
	}
	return c, c.validate()
}

var orderPrefix = regexp.MustCompile(`^[a-z0-9]{1,4}$`)

var binanceIntervals = map[string]bool{
	"1m": true, "3m": true, "5m": true, "15m": true, "30m": true,
	"1h": true, "2h": true, "4h": true, "6h": true, "8h": true, "12h": true, "1d": true,
}

func (c Config) validate() error {
	if len(c.Symbols) == 0 && !c.AllSymbols {
		return fmt.Errorf("symbols is empty (or set all_symbols: true)")
	}
	if c.BarLog != "all" && c.BarLog != "summary" {
		return fmt.Errorf("bar_log must be all or summary")
	}
	if c.OrderUSDT <= 0 {
		return fmt.Errorf("order_usdt must be positive")
	}
	if c.RiskUSDT < 0 {
		return fmt.Errorf("risk_usdt must not be negative")
	}
	if !orderPrefix.MatchString(c.OrderPrefix) {
		return fmt.Errorf("order_prefix must be 1-4 lowercase letters or digits")
	}
	if c.MaxAlgoOrders < 2 {
		return fmt.Errorf("max_algo_orders must be at least 2")
	}
	if c.History < 50 || c.History > 1500 {
		return fmt.Errorf("history must be within 50..1500")
	}
	for _, iv := range []string{c.Interval, c.EMA.Interval} {
		if !binanceIntervals[iv] {
			return fmt.Errorf("interval %q is not a Binance interval", iv)
		}
	}
	if c.PositionLog < 0 {
		return fmt.Errorf("position_log must not be negative")
	}
	if c.TrailStep < 0 || c.TrailInterval < 0 {
		return fmt.Errorf("trail_step and trail_interval must not be negative")
	}
	if _, _, err := c.restWindow(); err != nil {
		return err
	}
	if c.Strategy == "meanrev" {
		m := c.MeanRev
		switch {
		case m.MaxPerSide < 1:
			return fmt.Errorf("meanrev max_per_side must be at least 1")
		case m.BTCMove < 0 || m.BTCBars < 1 || m.DailyMaxLosses < 0 || m.MaxTickPct < 0:
			return fmt.Errorf("meanrev btc_move / btc_bars / daily_max_losses / max_tick_pct are invalid")
		case m.BTCSymbol != "" && !c.AllSymbols && !contains(c.Symbols, m.BTCSymbol):
			return fmt.Errorf("meanrev btc_symbol %s must be in symbols (or set btc_symbol: \"\")", m.BTCSymbol)
		}
	}
	return c.Params().Validate()
}

// Params are the strategy parameters of the config.
func (c Config) Params() strategy.SwingParams {
	return strategy.SwingParams{
		Frames: c.Frames, StopLoss: c.StopLoss, TrailingMult: c.TrailingMult, TakeProfit: c.TakeProfit,
		OncePerPivot: c.OncePerPivot, Long: c.Long, Short: c.Short,
		ATRPeriod: c.ATR.Period, ATRMinPct: c.ATR.MinPct, ATRMaxPct: c.ATR.MaxPct,
		UseEMA: c.EMA.Enabled, EMAPeriod: c.EMA.Period, SlopeBars: c.EMA.SlopeBars, FlatEps: c.EMA.FlatEps,
		Mode: c.Strategy,
		Chan: strategy.ChanParams{MinGap: c.Chan.MinGap, StopBuffer: c.Chan.StopBuffer,
			MinStop: c.Chan.MinStop, MaxStop: c.Chan.MaxStop, Trend: c.Chan.Trend, FixedStop: c.Chan.FixedStop},
		MeanRev: c.MeanRev.params(),
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (c Config) intervals() (main, trend time.Duration) {
	main, _ = data.ParseInterval(c.Interval)
	trend, _ = data.ParseInterval(c.EMA.Interval)
	return main, trend
}

// restWindow returns the rest window in minutes after 00:00 UTC; start == end
// means none.
func (c Config) restWindow() (start, end int, err error) {
	if c.Rest.Start == "" && c.Rest.End == "" {
		return 0, 0, nil
	}
	parse := func(s string) (int, error) {
		t, err := time.Parse("15:04", s)
		if err != nil {
			return 0, fmt.Errorf("rest: %q is not HH:MM", s)
		}
		return t.Hour()*60 + t.Minute(), nil
	}
	if start, err = parse(c.Rest.Start); err != nil {
		return
	}
	end, err = parse(c.Rest.End)
	return
}

// resting reports whether t is inside the rest window.
func (c Config) resting(t time.Time) bool {
	start, end, _ := c.restWindow()
	if start == end {
		return false
	}
	u := t.UTC()
	m := u.Hour()*60 + u.Minute()
	if start < end {
		return m >= start && m < end
	}
	return m >= start || m < end
}

// loadEnvFile sets the KEY=VALUE lines of path that are not already set in the
// environment. A missing file is not an error.
func loadEnvFile(path string) error {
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

// userWS is the private WebSocket base of the user data stream.
func (c Config) userWS() string {
	if c.Binance.UserWS != "" {
		return c.Binance.UserWS
	}
	ws := strings.TrimRight(c.Binance.WS, "/")
	if ws == "" {
		ws = "wss://fstream.binance.com/market"
	}
	if strings.HasSuffix(ws, "/market") {
		return strings.TrimSuffix(ws, "/market") + "/private"
	}
	return ws + "/private"
}
