#property strict
// eurusd_grid.mq5 — grid1.mq5 (M1 RSI 回穿剥头皮) 的 EURUSD 版。
//
// 开仓条件、每天连续止损上限、最长持仓、休息时段、新闻过滤、滑点 50 point 和 grid1 一样。
// 不同的是:
//   1. 固定手数 (InpLots)；止损止盈是固定金额 (InpSLMoney / InpTPMoney)，按品种的
//      tick value 换算成价格距离。EURUSD、USD 账户、0.1 手: 1 点 = 1 美元，5 美元 = 5 点。
//   2. 其他距离类参数用点 (pip) 写，不用价格比例: ATR 区间、走平阈值、最大点差。
//      黄金的比例值 (0.0005 / 0.00015) 套到 1.1x 的 EURUSD 上会差好几倍。
//   2. 大部分参数是代码里的常量，只开放下面几个。
//   3. 下单成交方式按品种设置 (CTrade 默认 FOK，部分经纪商的外汇品种不支持)。
//   4. 独立的 magic number；多了 [STATS] / [SIGNAL_SKIP] 诊断日志。

#include <Trade/Trade.mqh>
CTrade trade;

// ==================== 可修改的参数 ====================
input double InpLots                = 0.1;    // 每单固定手数
input double InpSLMoney             = 5.0;    // 止损金额 (账户币种，不含手续费；0 = 不设止损)
input double InpTPMoney             = 5.0;    // 止盈金额 (账户币种，不含手续费；0 = 不设止盈)
input double InpATRMinPips          = 0.8;    // M1 ATR 低于它不开仓 (点, 0=off)
input double InpATRMaxPips          = 3.0;    // M1 ATR 高于它不开仓 (点, 0=off)
input double InpMaxSpreadPips       = 1.0;    // 点差超过它不开仓 (点)
input bool   InpUseNewsFilter       = true;   // 重要新闻前后不开仓
input double InpADXMax              = 45;     // M1 ADX 达到它两边都不开 (0 = 关掉 ADX/DI 过滤)
input int    di_diff                = 42;     // M1 +DI 或 -DI 达到它两边都不开 (InpADXMax=0 时不起作用)

// ==================== 固定参数 (改代码才能改) ====================
// M1 信号 (同 grid1；RSI/ADX 是无量纲的，不用按品种调整)
const ENUM_TIMEFRAMES InpTF         = PERIOD_M1;
const int    InpEMAPeriod           = 50;
const int    InpRSIPeriod           = 14;
const double InpRSI_BuyBelow        = 30.0;
const double InpRSI_SellAbove       = 70.0;
const double InpRSI_ReturnBuffer    = 0.0;
// M15 EMA50 斜率方向过滤
const bool   InpUseEMADirFilter     = true;
const ENUM_TIMEFRAMES lt_ema_tf     = PERIOD_M15;
const int    lt_ema_period          = 50;
const int    lt_ema_slope_bars      = 3;
const double InpFlatEpsPips         = 0.6;    // 斜率小于这么多点算走平，两边都能开
const ENUM_TIMEFRAMES atr_tf        = PERIOD_M1;
const int    InpATRPeriod           = 14;
const ENUM_TIMEFRAMES adx_tf        = PERIOD_M1;
const int    InpADXPeriod           = 14;
const bool   InpUseADXWilder        = true;
const int    InpMaxSLPerDay         = 6;
// 时间和成本
const int    InpMinSecondsBetweenTrades = 60;
const string rest_start             = "23:00"; // 服务器时间；覆盖 23:59 换日
const string rest_end               = "06:00";
const int    InpMaxHoldingMinutes   = 120;    // 0=off
// 新闻
const string InpNewsCurrenciesOverride = "";  // 空 = 用品种的两个币种 (EUR,USD)
const int    InpNewsRefreshSeconds     = 300;
// magic = 这个 + 周期分钟数 (grid1 用 202603xx)
const ulong  InpMagicBase           = 20261100;

// -------------------- Internal state --------------------
datetime g_lastExitTime = 0;
double   g_prevRSI = 0.0;
bool     g_seenOverbought = false;
bool     g_seenOversold   = false;
ulong    InpMagic         = 0;
string   InpOrderComment  = "";

int      g_slCountToday = 0;
int      g_dayKey       = 0;
bool     g_haltedToday  = false;
bool     g_waitSignalAfterSL = false;
ulong    g_lastProcessedDeal = 0;
ulong    g_slCountedPosIds[];
ulong    g_tpCountedPosIds[];

// long term rsi direction filter (同 grid1，默认关闭)
bool   InpUseLTRSIFilter      = false;
ENUM_TIMEFRAMES lt_rsi_tf     = PERIOD_M30;
int    InpLTRSIPeriod         = 14;
double InpLTRSILongAbove      = 70.0;
double InpLTRSIShortBelow     = 30.0;

datetime g_lastNewsCheck = 0;
bool     g_newsBlocked   = false;

int handle_rsi_m1 = INVALID_HANDLE;
int handle_rsi_lt = INVALID_HANDLE;
int handle_ema_m1 = INVALID_HANDLE;
int handle_ema_lt = INVALID_HANDLE;
int handle_atr    = INVALID_HANDLE;
int handle_adx    = INVALID_HANDLE;

double atr_buffer[];
bool   atr_success = ArraySetAsSeries(atr_buffer, true);

// -------------------- Helpers --------------------
double Pt() { return SymbolInfoDouble(_Symbol, SYMBOL_POINT); }

// 1 pip: 5/3 位报价是 10 个 point (EURUSD 0.0001, USDJPY 0.01)，其他就是 1 个 point
double Pip()
{
   int d = (int)SymbolInfoInteger(_Symbol, SYMBOL_DIGITS);
   return (d == 3 || d == 5) ? Pt() * 10.0 : Pt();
}

string Px(double v) { return DoubleToString(v, (int)SymbolInfoInteger(_Symbol, SYMBOL_DIGITS)); }

bool IsBacktest()
{
   return (bool)MQLInfoInteger(MQL_TESTER);
}

int DayKey(datetime t)
{
   MqlDateTime dt;
   TimeToStruct(t, dt);
   return dt.year * 10000 + dt.mon * 100 + dt.day;
}

datetime StartOfToday()
{
   MqlDateTime dt;
   TimeToStruct(TimeCurrent(), dt);
   dt.hour = 0;
   dt.min  = 0;
   dt.sec  = 0;
   return StructToTime(dt);
}

bool AlreadyCounted(ulong &arr[], ulong id)
{
   for(int i = 0; i < ArraySize(arr); i++)
      if(arr[i] == id) return true;
   return false;
}

void MarkCounted(ulong &arr[], ulong id)
{
   int n = ArraySize(arr);
   ArrayResize(arr, n + 1);
   arr[n] = id;
}

string TrimString(string s)
{
   StringTrimLeft(s);
   StringTrimRight(s);
   return s;
}

bool StringInCsv(const string csv, const string token)
{
   string t = TrimString(token);
   StringToUpper(t);
   if(t == "") return false;

   string parts[];
   int n = StringSplit(csv, ',', parts);
   for(int i = 0; i < n; i++)
   {
      string p = TrimString(parts[i]);
      StringToUpper(p);
      if(p == t) return true;
   }
   return false;
}

string NewsCurrenciesCsv()
{
   string ov = TrimString(InpNewsCurrenciesOverride);
   if(ov != "")
      return ov;

   string base   = SymbolInfoString(_Symbol, SYMBOL_CURRENCY_BASE);
   string profit = SymbolInfoString(_Symbol, SYMBOL_CURRENCY_PROFIT);

   base = TrimString(base);
   StringToUpper(base);
   profit = TrimString(profit);
   StringToUpper(profit);

   if(base == "" && profit == "") return "";
   if(base == profit || profit == "") return base;
   if(base == "") return profit;
   return base + "," + profit;
}

bool IsHighNewsBlockEvent(string name)
{
   string n = name;
   StringToUpper(n);
   // USD (同 grid1)
   if(StringFind(n, "FOMC") >= 0) return true;
   if(StringFind(n, "INTEREST RATE") >= 0) return true;
   if(StringFind(n, "FED") >= 0) return true;
   if(StringFind(n, "POWELL") >= 0) return true;
   if(StringFind(n, "CPI") >= 0) return true;
   if(StringFind(n, "INFLATION") >= 0) return true;
   if(StringFind(n, "PCE") >= 0) return true;
   if(StringFind(n, "NON-FARM") >= 0) return true;
   if(StringFind(n, "PAYROLL") >= 0) return true;
   if(StringFind(n, "RETAIL SALES") >= 0) return true;
   if(StringFind(n, "UNEMPLOYMENT") >= 0) return true;
   if(StringFind(n, "JOBLESS") >= 0) return true;
   return false;
}

bool IsMediumNewsBlockEvent(string name)
{
   string n = name;
   StringToUpper(n);
   if(StringFind(n, "ADP") >= 0) return true;
   if(StringFind(n, "ISM") >= 0) return true;
   if(StringFind(n, "GDP") >= 0) return true;
   return false;
}

void SetupMagicAndComment()
{
   InpMagic = InpMagicBase + (ulong)(PeriodSeconds(InpTF) / 60);
   InpOrderComment = "eurgrid " + (string)InpMagic;
}

bool NewsBlockActive()
{
   if(!InpUseNewsFilter) return false;
   if(IsBacktest())      return false;

   string currencies_csv = NewsCurrenciesCsv();
   if(currencies_csv == "") return false;

   datetime now = TimeTradeServer();
   if(now <= 0) now = TimeCurrent();

   datetime from = now - 30 * 60;
   datetime to   = now + 30 * 60;

   MqlCalendarValue values[];
   ResetLastError();

   int count = CalendarValueHistory(values, from, to);
   if(count <= 0)
   {
      int err = GetLastError();
      if(err != 0 && err != 5402)
         PrintFormat("[NEWS] CalendarValueHistory failed err=%d", err);
      return false;
   }

   for(int i = 0; i < count; i++)
   {
      MqlCalendarEvent ev;
      ResetLastError();
      if(!CalendarEventById(values[i].event_id, ev))
      {
         PrintFormat("[NEWS] CalendarEventById failed event_id=%I64u err=%d",
                     values[i].event_id, GetLastError());
         continue;
      }

      MqlCalendarCountry country;
      ResetLastError();
      if(!CalendarCountryById(ev.country_id, country))
      {
         PrintFormat("[NEWS] CalendarCountryById failed country_id=%I64d err=%d",
                     ev.country_id, GetLastError());
         continue;
      }

      // 德国、法国等的事件 currency 都是 EUR，会一起被匹配
      string ev_ccy = country.currency;
      StringToUpper(ev_ccy);
      if(ev_ccy == "") continue;
      if(!StringInCsv(currencies_csv, ev_ccy))
         continue;

      bool isHighKeyword    = IsHighNewsBlockEvent(ev.name);
      bool isSelectedMedium = (ev.importance == CALENDAR_IMPORTANCE_MODERATE && IsMediumNewsBlockEvent(ev.name));

      int block_min = 0;
      if(isHighKeyword)
         block_min = 30;
      else if(isSelectedMedium)
         block_min = 15;
      else
         continue;

      datetime event_time = values[i].time;
      if(event_time <= 0) continue;

      int delta_sec = (int)(event_time - now);
      if(delta_sec <= block_min * 60 && delta_sec >= -block_min * 60)
      {
         PrintFormat("[NEWS_BLOCK] %s %s importance=%d window=%dmin event_time=%s now=%s delta_min=%.1f",
                     ev_ccy, ev.name, (int)ev.importance, block_min,
                     TimeToString(event_time, TIME_DATE | TIME_MINUTES),
                     TimeToString(now, TIME_DATE | TIME_MINUTES),
                     delta_sec / 60.0);
         return true;
      }
   }
   return false;
}

bool NewsBlockActiveCached()
{
   if(!InpUseNewsFilter) return false;
   if(IsBacktest())      return false;

   datetime now = TimeCurrent();
   int refresh_sec = InpNewsRefreshSeconds;
   if(refresh_sec <= 0) refresh_sec = 300;

   if(g_lastNewsCheck == 0 || (now - g_lastNewsCheck) >= refresh_sec)
   {
      g_lastNewsCheck = now;
      g_newsBlocked = NewsBlockActive();
      PrintFormat("[NEWS_CHECK] refreshed blocked=%d next_refresh_in=%d sec",
                  (int)g_newsBlocked, refresh_sec);
   }
   return g_newsBlocked;
}

void ResetDailyIfNeeded()
{
   int dk = DayKey(TimeCurrent());
   if(dk != g_dayKey)
   {
      g_dayKey = dk;
      g_slCountToday = 0;
      g_haltedToday = false;
      g_waitSignalAfterSL = false;
      g_seenOverbought = false;
      g_seenOversold   = false;
      g_lastProcessedDeal = 0;
      ArrayResize(g_slCountedPosIds, 0);
      ArrayResize(g_tpCountedPosIds, 0);
      g_lastNewsCheck = 0;
      g_newsBlocked   = false;
      PrintFormat("[DAY_RESET] New day %d: counters reset", g_dayKey);
   }
}

bool restrict_trading()
{
   datetime time_now  = TimeCurrent();
   datetime StartTime = StringToTime(TimeToString(time_now, TIME_DATE) + " " + rest_start);
   datetime EndTime   = StringToTime(TimeToString(time_now, TIME_DATE) + " " + rest_end);

   if(StartTime < EndTime && time_now > StartTime && time_now < EndTime)
      return true;
   if(StartTime > EndTime && (time_now > StartTime || time_now < EndTime))
      return true;
   return false;
}

double SpreadPips()
{
   double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK);
   double bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   if(ask <= 0.0 || bid <= 0.0) return -1.0;
   return (ask - bid) / Pip();
}

bool SpreadOk()
{
   double s = SpreadPips();
   if(s < 0.0) return false;
   return (InpMaxSpreadPips <= 0.0 || s <= InpMaxSpreadPips);
}

double LotStep()
{
   double step = SymbolInfoDouble(_Symbol, SYMBOL_VOLUME_STEP);
   if(step <= 0.0) step = 0.01;
   return step;
}

double MinLot()
{
   double v = SymbolInfoDouble(_Symbol, SYMBOL_VOLUME_MIN);
   if(v <= 0.0) v = 0.01;
   return v;
}

double MaxLot()
{
   double v = SymbolInfoDouble(_Symbol, SYMBOL_VOLUME_MAX);
   if(v <= 0.0) v = 100.0;
   return v;
}

// 按步长向下取整；不足最小手数时按最小手数 (同 grid1 的 NormalizeLot)
double FloorLot(double lot)
{
   lot = MathMin(lot, MaxLot());
   double step = LotStep();
   double rounded = MathFloor((lot + 1e-12) / step) * step;
   if(rounded < MinLot() - 1e-12) rounded = MinLot();
   return NormalizeDouble(rounded, 8);
}

double NormalizePrice(double price)
{
   int digits = (int)SymbolInfoInteger(_Symbol, SYMBOL_DIGITS);
   return NormalizeDouble(price, digits);
}

double EMA()
{
   if(handle_ema_m1 == INVALID_HANDLE) return 0.0;
   double b[];
   ArraySetAsSeries(b, true);
   if(CopyBuffer(handle_ema_m1, 0, 0, 1, b) != 1)
      return 0.0;
   return b[0];
}

double EMA_LT(int shift)
{
   if(handle_ema_lt == INVALID_HANDLE) return 0.0;
   double b[];
   ArraySetAsSeries(b, true);
   if(CopyBuffer(handle_ema_lt, 0, shift, 1, b) != 1)
      return 0.0;
   return b[0];
}

// +1 up, -1 down, 0 flat/unknown
int EMADirection()
{
   if(!InpUseEMADirFilter) return 0;

   int back = lt_ema_slope_bars;
   if(back < 1) back = 1;

   double e_now  = EMA_LT(1);
   double e_back = EMA_LT(1 + back);
   if(e_now <= 0.0 || e_back <= 0.0) return 0;

   double diff = e_now - e_back;
   double eps  = InpFlatEpsPips * Pip();

   if(MathAbs(diff) <= eps) return 0;
   return (diff > 0.0) ? +1 : -1;
}

double RSI()
{
   if(handle_rsi_m1 == INVALID_HANDLE) return 0.0;
   double b[];
   ArraySetAsSeries(b, true);
   if(CopyBuffer(handle_rsi_m1, 0, 0, 1, b) != 1)
      return 0.0;
   return b[0];
}

double RSI_LT()
{
   if(handle_rsi_lt == INVALID_HANDLE) return 0.0;
   double b[];
   ArraySetAsSeries(b, true);
   if(CopyBuffer(handle_rsi_lt, 0, 0, 1, b) != 1)
      return 0.0;
   return b[0];
}

// last CLOSED bar (shift=1)
double ATR()
{
   if(handle_atr == INVALID_HANDLE) return 0.0;
   if(CopyBuffer(handle_atr, 0, 1, 1, atr_buffer) <= 0) return 0.0;
   return atr_buffer[0];
}

bool ADX(double &adx, double &pdi, double &ndi)
{
   if(handle_adx == INVALID_HANDLE)
   {
      Print("invalid adx handle");
      return false;
   }

   double b_adx[], b_pdi[], b_ndi[];
   ArraySetAsSeries(b_adx, true);
   ArraySetAsSeries(b_pdi, true);
   ArraySetAsSeries(b_ndi, true);

   if(CopyBuffer(handle_adx, 0, 1, 1, b_adx) != 1) return false;
   if(CopyBuffer(handle_adx, 1, 1, 1, b_pdi) != 1) return false;
   if(CopyBuffer(handle_adx, 2, 1, 1, b_ndi) != 1) return false;

   adx = b_adx[0];
   pdi = b_pdi[0];
   ndi = b_ndi[0];
   return true;
}

bool RegimeOK()
{
   if(InpATRMinPips <= 0.0 && InpATRMaxPips <= 0.0) return true;

   double atr = ATR();
   if(atr <= 0.0) return true;

   double atr_pips = atr / Pip();
   if(InpATRMinPips > 0.0 && atr_pips < InpATRMinPips) return false;
   if(InpATRMaxPips > 0.0 && atr_pips > InpATRMaxPips) return false;
   return true;
}

bool DirectionAllowed(long dir)
{
   if(dir != 1 && dir != -1) return false;

   if(InpUseLTRSIFilter)
   {
      double r = RSI_LT();
      if(r > 0.0)
      {
         if(r > InpLTRSILongAbove && dir < 0)  return false;
         if(r < InpLTRSIShortBelow && dir > 0) return false;
      }
   }

   if(InpUseEMADirFilter)
   {
      int d = EMADirection();
      if(d > 0 && dir < 0) return false;
      if(d < 0 && dir > 0) return false;
   }

   if(InpADXMax > 0.0)
   {
      double adx, pdi, ndi;
      if(!ADX(adx, pdi, ndi)) return false;

      // 同 grid1: ADX 或任一 DI 超阈值时两边都不开
      bool strong = (adx >= InpADXMax) || (pdi >= di_diff) || (ndi >= di_diff);
      if(strong) return false;
   }

   return true;
}

bool IsMyPosition()
{
   if(PositionGetString(POSITION_SYMBOL) != _Symbol) return false;
   return ((ulong)PositionGetInteger(POSITION_MAGIC) == InpMagic);
}

bool HaveMyPosition()
{
   for(int i = PositionsTotal() - 1; i >= 0; --i)
   {
      ulong ticket = PositionGetTicket(i);
      if(ticket == 0) continue;
      if(!PositionSelectByTicket(ticket)) continue;
      if(IsMyPosition()) return true;
   }
   return false;
}

int DeviationPoints() { return 50; } // 同 grid1

void CloseMyPositions(const string why, bool onlyExpired)
{
   datetime now = TimeCurrent();
   int max_hold_seconds = InpMaxHoldingMinutes * 60;

   for(int i = PositionsTotal() - 1; i >= 0; --i)
   {
      ulong ticket = PositionGetTicket(i);
      if(ticket == 0) continue;
      if(!PositionSelectByTicket(ticket)) continue;
      if(!IsMyPosition()) continue;

      int held_seconds = (int)(now - (datetime)PositionGetInteger(POSITION_TIME));
      if(onlyExpired && held_seconds < max_hold_seconds) continue;

      trade.SetExpertMagicNumber(InpMagic);
      trade.SetDeviationInPoints(DeviationPoints());

      if(trade.PositionClose(ticket))
      {
         g_lastExitTime = now;
         PrintFormat("[%s_CLOSE] ticket=%I64u held=%d sec", why, ticket, held_seconds);
      }
      else
      {
         PrintFormat("[%s_CLOSE_FAIL] ticket=%I64u held=%d sec retcode=%u err=%d",
                     why, ticket, held_seconds, trade.ResultRetcode(), GetLastError());
      }
   }
}

void EnforceMaxHoldingTime()
{
   if(InpMaxHoldingMinutes <= 0) return;
   CloseMyPositions("MAX_HOLD", true);
}

// 固定手数 (按交易品种的步长取整，不足最小手数按最小手数)；当天止损满了返回 0
double LadderLot()
{
   if(g_slCountToday >= InpMaxSLPerDay)
      return 0.0;
   return FloorLot(InpLots);
}

// 1 手、价格变动 1.0 时的盈亏 (账户币种)。EURUSD + USD 账户 = 100000，
// 即 0.1 手每点 (0.0001) 1 美元。loss=true 用亏损方向的 tick value (非 USD 账户两者略有差别)。
double MoneyPerPriceUnitPerLot(bool loss)
{
   double tv = SymbolInfoDouble(_Symbol, loss ? SYMBOL_TRADE_TICK_VALUE_LOSS : SYMBOL_TRADE_TICK_VALUE_PROFIT);
   if(tv <= 0.0) tv = SymbolInfoDouble(_Symbol, SYMBOL_TRADE_TICK_VALUE);
   double ts = SymbolInfoDouble(_Symbol, SYMBOL_TRADE_TICK_SIZE);
   if(tv <= 0.0 || ts <= 0.0) return 0.0;
   return tv / ts;
}

// 固定金额 → 价格距离: money / (手数 × 每手每 1.0 价格的盈亏)；0 = 算不出来
double MoneyToDistance(double money, double lot, bool loss)
{
   double per = MoneyPerPriceUnitPerLot(loss);
   if(money <= 0.0 || lot <= 0.0 || per <= 0.0) return 0.0;
   return money / (lot * per);
}

bool TimeGateOk()
{
   if(g_lastExitTime != 0 && (TimeCurrent() - g_lastExitTime) < InpMinSecondsBetweenTrades)
      return false;
   return true;
}

// 同 grid1 OpenWithSLTP；止损止盈按固定金额换算成价格距离
bool OpenWithSLTP(long dir, double lot)
{
   if(dir == 0 || lot <= 0.0) return false;
   if(!DirectionAllowed(dir)) return false;

   double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK);
   double bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   if(ask <= 0.0 || bid <= 0.0) return false;

   double entry = (dir > 0) ? ask : bid;
   double sl = 0.0, tp = 0.0;
   double sl_dist = 0.0, tp_dist = 0.0;

   // 多单: 止损在 entry 下方，按 bid 触发；亏损 = (entry - sl) × 手数 × 每手价值，正好是设定金额
   // (不含手续费和滑点)。空单对称。
   if(InpSLMoney > 0.0)
   {
      sl_dist = MoneyToDistance(InpSLMoney, lot, true);
      if(sl_dist <= 0.0)
      {
         Print("[OPEN_FAIL] tick value unavailable -> cannot convert SL money to price");
         return false;
      }
      sl = NormalizePrice((dir > 0) ? entry - sl_dist : entry + sl_dist);
   }

   if(InpTPMoney > 0.0)
   {
      tp_dist = MoneyToDistance(InpTPMoney, lot, false);
      if(tp_dist <= 0.0)
      {
         Print("[OPEN_FAIL] tick value unavailable -> cannot convert TP money to price");
         return false;
      }
      tp = NormalizePrice((dir > 0) ? entry + tp_dist : entry - tp_dist);
   }

   trade.SetExpertMagicNumber(InpMagic);
   trade.SetDeviationInPoints(DeviationPoints());

   bool ok = (dir > 0)
      ? trade.Buy(lot, _Symbol, 0.0, sl, tp, InpOrderComment)
      : trade.Sell(lot, _Symbol, 0.0, sl, tp, InpOrderComment);

   double atr = ATR();
   if(ok)
   {
      double adx = 0, pdi = 0, ndi = 0;
      ADX(adx, pdi, ndi);
      PrintFormat("[OPEN] %s lot=%.2f SLcountToday=%d entry=%s SL=%s (%.1f pips) TP=%s (%.1f pips) spread=%.1f atr=%.2f pips adx=%.2f +di=%.2f -di=%.2f ema_dir=%d",
                  (dir > 0 ? "BUY" : "SELL"), lot, g_slCountToday, Px(entry),
                  Px(sl), sl_dist / Pip(), Px(tp), tp_dist / Pip(), SpreadPips(),
                  atr / Pip(), adx, pdi, ndi, EMADirection());
   }
   else
   {
      PrintFormat("[OPEN_FAIL] %s lot=%.2f retcode=%u err=%d",
                  (dir > 0 ? "BUY" : "SELL"), lot, trade.ResultRetcode(), GetLastError());
   }
   return ok;
}

// Scan today's deals and process new exits (SL/TP)
void UpdateFromHistory()
{
   datetime from = StartOfToday();
   datetime to   = TimeCurrent();
   if(!HistorySelect(from, to)) return;

   int total = (int)HistoryDealsTotal();
   for(int i = 0; i < total; i++)
   {
      ulong deal = HistoryDealGetTicket(i);
      if(deal == 0) continue;
      if(deal <= g_lastProcessedDeal) continue;

      if(HistoryDealGetString(deal, DEAL_SYMBOL) != _Symbol) continue;
      if((ulong)HistoryDealGetInteger(deal, DEAL_MAGIC) != InpMagic) continue;
      if(HistoryDealGetInteger(deal, DEAL_ENTRY) != DEAL_ENTRY_OUT) continue;

      long reason = HistoryDealGetInteger(deal, DEAL_REASON);
      datetime deal_time = (datetime)HistoryDealGetInteger(deal, DEAL_TIME);

      ulong pos_id = (ulong)HistoryDealGetInteger(deal, DEAL_POSITION_ID);
      if(pos_id == 0)
         pos_id = (ulong)HistoryDealGetInteger(deal, DEAL_ORDER);

      if(reason == DEAL_REASON_SL)
      {
         if(!AlreadyCounted(g_slCountedPosIds, pos_id))
         {
            MarkCounted(g_slCountedPosIds, pos_id);
            g_lastExitTime = (datetime)MathMax((long)g_lastExitTime, (long)deal_time);
            g_slCountToday++;
            PrintFormat("[SL_HIT] pos=%I64u deal=%I64u SLcountToday=%d", pos_id, deal, g_slCountToday);

            if(g_slCountToday >= InpMaxSLPerDay)
            {
               g_haltedToday = true;
               g_waitSignalAfterSL = false;
               Print("[HALT] Max SL reached today. Trading disabled until next day.");
            }
            else
            {
               g_waitSignalAfterSL = true;
               g_seenOverbought = false;
               g_seenOversold   = false;
            }
         }
      }
      else if(reason == DEAL_REASON_TP)
      {
         if(!AlreadyCounted(g_tpCountedPosIds, pos_id))
         {
            MarkCounted(g_tpCountedPosIds, pos_id);
            g_slCountToday = 0;
            g_waitSignalAfterSL = false;
            g_haltedToday = false;
            g_seenOverbought = false;
            g_seenOversold   = false;
            PrintFormat("[TP_HIT] pos=%I64u deal=%I64u -> SLcountToday=0", pos_id, deal);
         }
      }

      if(deal > g_lastProcessedDeal)
         g_lastProcessedDeal = deal;
   }
}

// -------------------- Main --------------------
int OnInit()
{
   if(!SymbolSelect(_Symbol, true))
   {
      Print("Failed to select symbol: ", _Symbol);
      return INIT_FAILED;
   }

   string base   = SymbolInfoString(_Symbol, SYMBOL_CURRENCY_BASE);
   string profit = SymbolInfoString(_Symbol, SYMBOL_CURRENCY_PROFIT);
   if(base != "EUR" || profit != "USD")
      PrintFormat("[INIT][WARN] %s is %s/%s; pip-based defaults are tuned for EURUSD", _Symbol, base, profit);

   SetupMagicAndComment();
   // CTrade 默认用 FOK 成交方式；很多经纪商的外汇品种只支持 IOC 或 RETURN，
   // 用 FOK 会被拒 (retcode 10030 Unsupported filling mode)。按品种实际支持的设置。
   trade.SetTypeFillingBySymbol(_Symbol);
   PrintFormat("[INIT] filling modes allowed=%d (1=FOK 2=IOC 4=BOC) exec mode=%d trade mode=%d",
               (int)SymbolInfoInteger(_Symbol, SYMBOL_FILLING_MODE),
               (int)SymbolInfoInteger(_Symbol, SYMBOL_TRADE_EXEMODE),
               (int)SymbolInfoInteger(_Symbol, SYMBOL_TRADE_MODE));
   g_dayKey = DayKey(TimeCurrent());

   handle_rsi_m1 = iRSI(_Symbol, InpTF, InpRSIPeriod, PRICE_CLOSE);
   handle_rsi_lt = iRSI(_Symbol, lt_rsi_tf, InpLTRSIPeriod, PRICE_CLOSE);
   handle_ema_m1 = iMA(_Symbol, InpTF, InpEMAPeriod, 0, MODE_EMA, PRICE_CLOSE);
   handle_ema_lt = iMA(_Symbol, lt_ema_tf, lt_ema_period, 0, MODE_EMA, PRICE_CLOSE);
   handle_atr    = iATR(_Symbol, atr_tf, InpATRPeriod);
   handle_adx    = InpUseADXWilder ? iADXWilder(_Symbol, adx_tf, InpADXPeriod)
                                   : iADX(_Symbol, adx_tf, InpADXPeriod);

   if(handle_rsi_m1 == INVALID_HANDLE || handle_rsi_lt == INVALID_HANDLE ||
      handle_ema_m1 == INVALID_HANDLE || handle_ema_lt == INVALID_HANDLE ||
      handle_atr    == INVALID_HANDLE || handle_adx    == INVALID_HANDLE)
   {
      Print("Failed to create indicator handles");
      return INIT_FAILED;
   }

   g_prevRSI = RSI();
   g_lastNewsCheck = 0;
   g_newsBlocked   = false;

   if(InpUseNewsFilter && !IsBacktest())
   {
      datetime now = TimeTradeServer();
      if(now <= 0) now = TimeCurrent();
      MqlCalendarValue tmp[];
      ResetLastError();
      int n = CalendarValueHistory(tmp, now, now + 3600);
      PrintFormat("[INIT][NEWS] probe_count=%d err=%d currencies=%s refresh=%d",
                  n, GetLastError(), NewsCurrenciesCsv(), InpNewsRefreshSeconds);
   }
   else if(IsBacktest())
   {
      Print("[INIT][NEWS] disabled in Strategy Tester");
   }

   double lot0 = FloorLot(InpLots);
   double slD = MoneyToDistance(InpSLMoney, lot0, true), tpD = MoneyToDistance(InpTPMoney, lot0, false);
   PrintFormat("[INIT] %s TF=%d Magic=%I64u pip=%s digits=%d contract=%.0f %s | lot=%.2f SL %.2f = %.1f pips TP %.2f = %.1f pips | ATR=[%.2f, %.2f] pips flatEps=%.2f pips maxSpread=%.2f pips ADXmax=%.1f di=%d rest=%s-%s news=%d",
               _Symbol, (int)InpTF, InpMagic, Px(Pip()), (int)SymbolInfoInteger(_Symbol, SYMBOL_DIGITS),
               SymbolInfoDouble(_Symbol, SYMBOL_TRADE_CONTRACT_SIZE), AccountInfoString(ACCOUNT_CURRENCY),
               lot0, InpSLMoney, slD / Pip(), InpTPMoney, tpD / Pip(),
               InpATRMinPips, InpATRMaxPips, InpFlatEpsPips, InpMaxSpreadPips,
               InpADXMax, di_diff, rest_start, rest_end, (int)InpUseNewsFilter);
   if(MathAbs(lot0 - InpLots) > 1e-8)
      PrintFormat("[INIT][WARN] InpLots %.4f 按品种步长/最小手数调整为 %.2f", InpLots, lot0);

   return INIT_SUCCEEDED;
}

double OnTester()
{
   return -TesterStatistics(STAT_BALANCE_DDREL_PERCENT);
}

// -------------------- 诊断: 每 15 分钟打印一次各道关卡挡掉了多少个 tick --------------------
enum ENUM_BLOCK
{
   BLK_HALTED = 0, BLK_SPREAD, BLK_REST, BLK_HAVEPOS, BLK_ATR_LOW, BLK_ATR_HIGH, BLK_NEWS,
   BLK_NO_SIGNAL, BLK_WAIT_AFTER_SL, BLK_TIME_GAP, BLK_EMA_SIDE, BLK_DIRECTION, BLK_OPEN_FAIL,
   BLK_OPENED, BLK_COUNT
};
string   g_blkNames[BLK_COUNT] = {"已停(当日止损满)", "点差", "休息时段", "已有持仓", "ATR太小", "ATR太大", "新闻",
                                  "无RSI回穿", "止损后等信号", "平仓间隔", "价格在EMA错的一侧", "趋势/ADX过滤", "下单失败/手数不足",
                                  "开仓"};
long     g_blk[BLK_COUNT];
long     g_ticks = 0;
double   g_spreadMin = DBL_MAX, g_spreadMax = 0, g_atrMin = DBL_MAX, g_atrMax = 0;
datetime g_statsAt = 0;

void Block(int k) { g_blk[k]++; }

void PrintStats(bool force)
{
   datetime now = TimeCurrent();
   if(g_statsAt == 0) g_statsAt = now;
   if(!force && now - g_statsAt < 900) return; // 每 15 分钟

   string s = "";
   for(int k = 0; k < BLK_COUNT; k++)
      if(g_blk[k] > 0) s += StringFormat(" %s=%I64d", g_blkNames[k], g_blk[k]);
   PrintFormat("[STATS] %s ~ %s ticks=%I64d |%s | 点差 %.2f~%.2f 点 (上限 %.2f) | M1 ATR %.2f~%.2f 点 (区间 %.2f~%.2f)",
               TimeToString(g_statsAt, TIME_DATE | TIME_MINUTES), TimeToString(now, TIME_DATE | TIME_MINUTES), g_ticks, s,
               g_spreadMin == DBL_MAX ? 0.0 : g_spreadMin, g_spreadMax, InpMaxSpreadPips,
               g_atrMin == DBL_MAX ? 0.0 : g_atrMin, g_atrMax, InpATRMinPips, InpATRMaxPips);

   ArrayInitialize(g_blk, 0);
   g_ticks = 0;
   g_spreadMin = DBL_MAX; g_spreadMax = 0; g_atrMin = DBL_MAX; g_atrMax = 0;
   g_statsAt = now;
}

void OnTick()
{
   ResetDailyIfNeeded();
   UpdateFromHistory();
   EnforceMaxHoldingTime();
   PrintStats(false);
   g_ticks++;

   double sp = SpreadPips();
   if(sp >= 0.0) { g_spreadMin = MathMin(g_spreadMin, sp); g_spreadMax = MathMax(g_spreadMax, sp); }
   double atrNow = ATR() / Pip();
   if(atrNow > 0.0) { g_atrMin = MathMin(g_atrMin, atrNow); g_atrMax = MathMax(g_atrMax, atrNow); }

   if(g_haltedToday) { Block(BLK_HALTED); return; }
   if(!SpreadOk())   { Block(BLK_SPREAD); return; }
   if(restrict_trading()) { Block(BLK_REST); return; }
   if(HaveMyPosition()) { Block(BLK_HAVEPOS); return; }
   if(!RegimeOK())
   {
      Block((InpATRMinPips > 0.0 && atrNow < InpATRMinPips) ? BLK_ATR_LOW : BLK_ATR_HIGH);
      return;
   }
   if(NewsBlockActiveCached()) { Block(BLK_NEWS); return; }

   double ema = EMA();
   double rsi = RSI();
   if(ema <= 0.0 || rsi <= 0.0)
   {
      if(rsi > 0.0) g_prevRSI = rsi;
      return;
   }

   double bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK);
   if(bid <= 0.0 || ask <= 0.0) return;

   if(rsi >= InpRSI_SellAbove) g_seenOverbought = true;
   if(rsi <= InpRSI_BuyBelow)  g_seenOversold   = true;

   double sellReturnLevel = InpRSI_SellAbove - InpRSI_ReturnBuffer;
   double buyReturnLevel  = InpRSI_BuyBelow  + InpRSI_ReturnBuffer;

   bool sellSignal = (g_seenOverbought && g_prevRSI >= sellReturnLevel && rsi < sellReturnLevel);
   bool buySignal  = (g_seenOversold   && g_prevRSI <= buyReturnLevel  && rsi > buyReturnLevel);

   if(!(buySignal || sellSignal))
   {
      Block(g_waitSignalAfterSL ? BLK_WAIT_AFTER_SL : BLK_NO_SIGNAL);
      g_prevRSI = rsi;
      return;
   }

   if(!TimeGateOk())
   {
      Block(BLK_TIME_GAP);
      g_prevRSI = rsi;
      return;
   }

   double lot = LadderLot();
   if(lot <= 0.0) return;

   long dir = 0;
   if(buySignal && bid < ema)       dir = +1;
   else if(sellSignal && ask > ema) dir = -1;

   if(dir == 0)
   {
      Block(BLK_EMA_SIDE);
      PrintFormat("[SIGNAL_SKIP] %s 回穿但价格在 EMA 错的一侧: bid=%s ema=%s rsi %.2f→%.2f",
                  buySignal ? "BUY" : "SELL", Px(bid), Px(ema), g_prevRSI, rsi);
   }
   else if(!DirectionAllowed(dir))
   {
      Block(BLK_DIRECTION);
      double adx = 0, pdi = 0, ndi = 0;
      ADX(adx, pdi, ndi);
      PrintFormat("[SIGNAL_SKIP] %s 被趋势/ADX 过滤: ema_dir=%d adx=%.1f +di=%.1f -di=%.1f (adx上限 %.0f, di上限 %d)",
                  dir > 0 ? "BUY" : "SELL", EMADirection(), adx, pdi, ndi, InpADXMax, di_diff);
   }
   else
   {
      PrintFormat("prev rsi %.2f current rsi %.2f ema %s", g_prevRSI, rsi, Px(ema));
      if(OpenWithSLTP(dir, lot))
      {
         Block(BLK_OPENED);
         g_waitSignalAfterSL = false;
         g_seenOversold = false;
         g_seenOverbought = false;
      }
      else
         Block(BLK_OPEN_FAIL);
   }

   g_prevRSI = rsi;
}

void OnDeinit(const int reason)
{
   PrintStats(true);
   if(handle_atr    != INVALID_HANDLE) IndicatorRelease(handle_atr);
   if(handle_rsi_m1 != INVALID_HANDLE) IndicatorRelease(handle_rsi_m1);
   if(handle_rsi_lt != INVALID_HANDLE) IndicatorRelease(handle_rsi_lt);
   if(handle_ema_m1 != INVALID_HANDLE) IndicatorRelease(handle_ema_m1);
   if(handle_ema_lt != INVALID_HANDLE) IndicatorRelease(handle_ema_lt);
   if(handle_adx    != INVALID_HANDLE) IndicatorRelease(handle_adx);
}
