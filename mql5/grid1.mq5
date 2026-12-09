#property strict

#include <Trade/Trade.mqh>
CTrade trade;

// -------------------- Inputs --------------------
// M1 signal settings
input ENUM_TIMEFRAMES InpTF          = PERIOD_M1;
input int    InpEMAPeriod            = 50;
input int    InpRSIPeriod            = 14;
input double InpRSI_BuyBelow         = 30.0;
input double InpRSI_SellAbove        = 70.0;
input double InpRSI_ReturnBuffer     = 0.0;
// -------------------- EMA50 slope direction filter (entry-only) --------------------
input bool   InpUseEMADirFilter     = true;
input ENUM_TIMEFRAMES lt_ema_tf     = PERIOD_M15;
input int    lt_ema_period          = 50;     // EMA period (EMA50)
input int    lt_ema_slope_bars      = 3;      // slope measured between bar 1 and bar (1+this)
input double InpFlatEpsFrac         = 0.0002;

// -------------------- Risk/exit --------------------
// Switch between:
// - ATR-based SL/TP:   SL distance = ATR * InpSL_Frac, TP distance = SL_dist * InpTP_Frac
// - Price-fraction SL/TP (old): SL distance = entry * InpSL_Frac, TP distance = entry * (InpSL_Frac*InpTP_Frac)
input bool   use_atr_sl             = false;
input double InpSL_Frac             = 0.002;  // multiple of atr if use_atr_sl=true, else fraction of entry price
input double InpTP_Frac             = 0.5;    // TP as fraction of SL distance
// ATR band as fraction of price: atr_frac = ATR / midPrice
input ENUM_TIMEFRAMES atr_tf        = PERIOD_M1;
input int    InpATRPeriod           = 14;
input double InpATRMinFrac          = 0.0005; // min atr fraction (0=off)
input double InpATRMaxFrac          = 0.002;  // max atr fraction (0=off)
input ENUM_TIMEFRAMES adx_tf        = PERIOD_M1;
input int    InpADXPeriod           = 14;
input bool   InpUseADXWilder        = false;  // false = normal ADX, true = ADX Wilder
input double InpADXMax              = 45;     // adx threshold to determine trend (0=off)
input int    di_diff                = 9;      // adx di difference for trend
// Daily stop after N SL (also defines maximum attempts)
input int    InpMaxSLPerDay         = 6;      // max attempts per day with consecutive loss
input double InpBaseLotBalanceFrac  = 1;      // fraction of balance used to compute base lot

// Trading rest period (blocks all opens)
input int    InpMinSecondsBetweenTrades = 60; // min seconds between trades
input string rest_start             = "22:00";
input string rest_end               = "22:00";
input double max_spread_fraction    = 0.0001;
input int    InpMaxHoldingMinutes   = 0;      // max holding time in minutes (0=off)

// -------------------- News filter --------------------
input bool   InpUseNewsFilter          = true;   // block new entries around news
input string InpNewsCurrenciesOverride = "";     // e.g. "USD,EUR"; empty => use symbol currencies
input int    InpNewsRefreshSeconds     = 300;    // refresh news cache every N seconds (300 = 5 min)

// -------------------- Internal state --------------------
datetime g_lastExitTime = 0;
double   g_prevRSI = 0.0;
bool     g_seenOverbought = false;
bool     g_seenOversold   = false;
ulong    InpMagic         = 0;
string   InpOrderComment  = "";

// Daily SL tracking
int      g_slCountToday = 0;
int      g_dayKey       = 0;     // YYYYMMDD
bool     g_haltedToday  = false;

// After SL, wait for a new signal before next attempt
bool     g_waitSignalAfterSL = false;

// Deal processing marker
ulong    g_lastProcessedDeal = 0;

// Track positions already counted today (for SL/TP)
ulong    g_slCountedPosIds[];
ulong    g_tpCountedPosIds[];

// long term rsi direction filter
bool   InpUseLTRSIFilter      = false;
ENUM_TIMEFRAMES lt_rsi_tf     = PERIOD_M30;
int    InpLTRSIPeriod         = 14;
double InpLTRSILongAbove      = 70.0;   // M30 RSI > this => only LONG allowed
double InpLTRSIShortBelow     = 30.0;   // M30 RSI < this => only SHORT allowed

// News cache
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
   // user override has priority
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
   // Tier 1
   if(StringFind(n, "FOMC") >= 0) return true;
   if(StringFind(n, "INTEREST RATE") >= 0) return true;
   if(StringFind(n, "FED") >= 0) return true;
   if(StringFind(n, "POWELL") >= 0) return true;
   if(StringFind(n, "CPI") >= 0) return true;
   if(StringFind(n, "INFLATION") >= 0) return true;
   if(StringFind(n, "PCE") >= 0) return true;
   if(StringFind(n, "NON-FARM") >= 0) return true;
   if(StringFind(n, "PAYROLL") >= 0) return true;
   // Tier 2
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
   switch(InpTF)
   {
      case PERIOD_M1:
         InpMagic = 20260301;
         break;

      case PERIOD_M2:
         InpMagic = 20260302;
         break;

      default:
         InpMagic = 20260300;
         break;
   }

   InpOrderComment = "scalp " + (string)InpMagic;
}

// Returns true if we are inside the block window of a relevant news event
bool NewsBlockActive()
{
   if(!InpUseNewsFilter) return false;
   if(IsBacktest())      return false;

   string currencies_csv = NewsCurrenciesCsv();
   if(currencies_csv == "") return false;

   // Need enough range to cover both:
   // - high importance: 30 min before/after
   // - custom high events: 30 min before/after
   // - custom medium events: 15 min before/after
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
      if(err != 0 && err != 5402) // 5402 = no calendar data for request
         PrintFormat("[NEWS] CalendarValueHistory failed err=%d", err);
      return false;
   }

   for(int i = 0; i < count; i++)
   {
      MqlCalendarEvent ev;
      ResetLastError();
      if(!CalendarEventById(values[i].event_id, ev))
      {
         int err = GetLastError();
         PrintFormat("[NEWS] CalendarEventById failed event_id=%I64u err=%d",
                     values[i].event_id, err);
         continue;
      }

      MqlCalendarCountry country;
      ResetLastError();
      if(!CalendarCountryById(ev.country_id, country))
      {
         int err = GetLastError();
         PrintFormat("[NEWS] CalendarCountryById failed country_id=%I64d err=%d",
                     ev.country_id, err);
         continue;
      }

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

      if(delta_sec <= block_min * 60 &&
         delta_sec >= -block_min * 60)
      {
         PrintFormat("[NEWS_BLOCK] %s %s importance=%d window=%dmin highKeyword=%d mediumSelected=%d event_time=%s now=%s delta_min=%.1f",
                     ev_ccy,
                     ev.name,
                     (int)ev.importance,
                     block_min,
                     (int)isHighKeyword,
                     (int)isSelectedMedium,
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

      // force news cache refresh on new day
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

bool SpreadOk()
{
   double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK);
   double bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   if(ask <= 0.0 || bid <= 0.0) return false;

   double mid = 0.5 * (ask + bid);
   double spread_pct = (ask - bid) / mid;
   return spread_pct <= max_spread_fraction;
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

double NormalizeLot(double lot)
{
   lot = MathMax(lot, MinLot());
   lot = MathMin(lot, MaxLot());

   double step = LotStep();
   double n = MathFloor((lot + 1e-12) / step);
   double rounded = n * step;
   rounded = MathMax(rounded, MinLot());
   return rounded;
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

// EMA50 direction: +1 up, -1 down, 0 flat/unknown
int EMADirection()
{
   if(!InpUseEMADirFilter) return 0;

   int back = lt_ema_slope_bars;
   if(back < 1) back = 1;

   // Use CLOSED bars to avoid flicker: compare bar 1 vs bar (1+back)
   double e_now  = EMA_LT(1);
   double e_back = EMA_LT(1 + back);
   if(e_now <= 0.0 || e_back <= 0.0) return 0;

   double diff = e_now - e_back;

   double bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK);
   if(bid <= 0.0 || ask <= 0.0) return 0;

   double mid = 0.5 * (bid + ask);
   if(mid <= 0.0) return 0;

   double eps = mid * InpFlatEpsFrac;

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

// ATR helper - last CLOSED bar (shift=1)
double ATR(int period)
{
   if(period <= 0) return 0.0;
   if(handle_atr == INVALID_HANDLE) return 0.0;
   if(CopyBuffer(handle_atr, 0, 1, 1, atr_buffer) <= 0) return 0.0;
   return atr_buffer[0];
}

// ADX helper on InpTF (buffer 0 = ADX main line)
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
   if(InpATRMinFrac > 0.0 || InpATRMaxFrac > 0.0)
   {
      double atr = ATR(InpATRPeriod);
      if(atr > 0.0)
      {
         double bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
         double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK);
         if(bid > 0.0 && ask > 0.0)
         {
            double mid = 0.5 * (bid + ask);
            if(mid > 0.0)
            {
               double atr_frac = atr / mid;

               if(InpATRMinFrac > 0.0 && atr_frac < InpATRMinFrac)
                  return false;
               if(InpATRMaxFrac > 0.0 && atr_frac > InpATRMaxFrac)
                  return false;
            }
         }
      }
   }

   return true;
}

// DirectionAllowed combines:
// - long term RSI filter
// - long term EMA50 slope filter
// Note: no direction stop => do NOT close trades, only block new entries.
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
      if(d != 0)
      {
         if(d > 0 && dir < 0) return false;
         if(d < 0 && dir > 0) return false;
      }
   }

   if(InpADXMax > 0.0)
   {
      double adx, pdi, ndi;
      if(ADX(adx, pdi, ndi))
      {
         //bool strongUp   = (adx >= InpADXMax) && (pdi > ndi) && ((pdi - ndi) >= di_diff);
         //bool strongDown = (adx >= InpADXMax) && (ndi > pdi) && ((ndi - pdi) >= di_diff);
         bool strongUp   = (adx >= InpADXMax) || (pdi >= di_diff) || (ndi >= di_diff);
         bool strongDown = (adx >= InpADXMax) || (pdi >= di_diff) || (ndi >= di_diff);

         if(strongUp && dir < 0) return false;
         if(strongDown && dir > 0) return false;
      }
      else
      {
         return false;
      }
   }

   return true;
}

bool HaveMyPosition()
{
   for(int i = PositionsTotal() - 1; i >= 0; --i)
   {
      ulong ticket = PositionGetTicket(i);
      if(ticket == 0) continue;
      if(!PositionSelectByTicket(ticket)) continue;

      string sym = PositionGetString(POSITION_SYMBOL);
      if(sym != _Symbol) continue;

      long posMagic = PositionGetInteger(POSITION_MAGIC);
      if((ulong)posMagic == InpMagic)
         return true;
   }
   return false;
}

void EnforceMaxHoldingTime()
{
   if(InpMaxHoldingMinutes <= 0) return;

   datetime now = TimeCurrent();
   int max_hold_seconds = InpMaxHoldingMinutes * 60;

   for(int i = PositionsTotal() - 1; i >= 0; --i)
   {
      ulong ticket = PositionGetTicket(i);
      if(ticket == 0) continue;
      if(!PositionSelectByTicket(ticket)) continue;

      string sym = PositionGetString(POSITION_SYMBOL);
      if(sym != _Symbol) continue;

      long posMagic = PositionGetInteger(POSITION_MAGIC);
      if((ulong)posMagic != InpMagic) continue;

      datetime open_time = (datetime)PositionGetInteger(POSITION_TIME);
      if(open_time <= 0) continue;

      int held_seconds = (int)(now - open_time);
      if(held_seconds < max_hold_seconds) continue;

      trade.SetExpertMagicNumber(InpMagic);
      trade.SetDeviationInPoints(50);

      if(trade.PositionClose(ticket))
      {
         g_lastExitTime = now;
         PrintFormat("[MAX_HOLD_CLOSE] ticket=%I64u held=%d sec limit=%d sec",
                     ticket, held_seconds, max_hold_seconds);
      }
      else
      {
         PrintFormat("[MAX_HOLD_CLOSE_FAIL] ticket=%I64u held=%d sec err=%d",
                     ticket, held_seconds, GetLastError());
      }
   }
}

double BaseLotFromBalanceFrac()
{
   double frac = InpBaseLotBalanceFrac;
   if(frac <= 0.0) return MinLot();

   double bal = AccountInfoDouble(ACCOUNT_BALANCE);
   if(bal <= 0.0) return MinLot();

   double bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK);
   if(bid <= 0.0 || ask <= 0.0) return MinLot();

   double price = 0.5 * (bid + ask);

   double cs = SymbolInfoDouble(_Symbol, SYMBOL_TRADE_CONTRACT_SIZE);
   if(cs <= 0.0) cs = 1.0;

   double notionalPerLot = cs * price;
   if(notionalPerLot <= 0.0) return MinLot();

   double targetNotional = bal * frac;
   double lot = targetNotional / notionalPerLot;

   return NormalizeLot(lot);
}

// Ladder: multiplier = 2^(floor(attemptIndex/2)) => 1,1,2,2,4,4,...
double LadderLot()
{
   if(g_slCountToday >= InpMaxSLPerDay)
      return 0.0;

   int attemptIndex = g_slCountToday;
   int exp = attemptIndex / 2;
   double multiplier = MathPow(2.0, (double)exp);

   double baseLot = BaseLotFromBalanceFrac();
   // double lot = baseLot * multiplier;
   double lot = baseLot;

   return NormalizeLot(lot);
}

bool TimeGateOk()
{
   if(g_lastExitTime != 0 && (TimeCurrent() - g_lastExitTime) < InpMinSecondsBetweenTrades)
      return false;
   return true;
}

bool OpenWithSLTP(long dir, double lot)
{
   if(dir == 0 || lot <= 0.0) return false;
   if(!DirectionAllowed(dir)) return false;

   double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK);
   double bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   if(ask <= 0.0 || bid <= 0.0) return false;

   double mid = 0.5 * (ask + bid);
   double entry = (dir > 0) ? ask : bid;

   double sl = 0.0, tp = 0.0;

   double atr = ATR(InpATRPeriod);
   double atr_frac = (mid > 0.0 && atr > 0.0) ? (atr / mid) : 0.0;

   double sl_dist = 0.0;
   double tp_dist = 0.0;

   if(InpSL_Frac > 0.0)
   {
      if(use_atr_sl)
      {
         if(atr <= 0.0)
         {
            Print("[OPEN_FAIL] ATR unavailable -> cannot compute ATR SL");
            return false;
         }
         sl_dist = atr * InpSL_Frac;
      }
      else
      {
         sl_dist = entry * InpSL_Frac;
      }

      sl = (dir > 0) ? (entry - sl_dist) : (entry + sl_dist);
      sl = NormalizePrice(sl);
   }

   if(InpTP_Frac > 0.0 && sl_dist > 0.0)
   {
      tp_dist = sl_dist * InpTP_Frac;
      tp = (dir > 0) ? (entry + tp_dist) : (entry - tp_dist);
      tp = NormalizePrice(tp);
   }

   trade.SetExpertMagicNumber(InpMagic);
   trade.SetDeviationInPoints(50);

   bool ok = (dir > 0)
      ? trade.Buy(lot, _Symbol, 0.0, sl, tp, InpOrderComment)
      : trade.Sell(lot, _Symbol, 0.0, sl, tp, InpOrderComment);

   if(ok)
   {
      int ema_dir = EMADirection();
      double adx, pdi, ndi;
      ADX(adx, pdi, ndi);

      PrintFormat("[OPEN v20260322] %s lot=%.2f SLcountToday=%d SL=%.2f TP=%.2f atr frac=%.5f adx=%.2f +di=%.2f -di=%.2f di_diff=%.2f ema dir=%d use_atr_sl=%d use_adx_wilder=%d",
                  (dir > 0 ? "BUY" : "SELL"), lot, g_slCountToday, sl, tp, atr_frac,
                  adx, pdi, ndi, pdi - ndi, ema_dir, (int)use_atr_sl, (int)InpUseADXWilder);
   }
   else
   {
      PrintFormat("[OPEN_FAIL] %s lot=%.2f err=%d",
                  (dir > 0 ? "BUY" : "SELL"), lot, GetLastError());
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
   if(total <= 0) return;

   for(int i = 0; i < total; i++)
   {
      ulong deal = HistoryDealGetTicket(i);
      if(deal == 0) continue;
      if(deal <= g_lastProcessedDeal) continue;

      string sym = (string)HistoryDealGetString(deal, DEAL_SYMBOL);
      if(sym != _Symbol) continue;

      long magic = (long)HistoryDealGetInteger(deal, DEAL_MAGIC);
      if((ulong)magic != InpMagic) continue;

      long entry = (long)HistoryDealGetInteger(deal, DEAL_ENTRY);
      if(entry != DEAL_ENTRY_OUT) continue;

      long reason = (long)HistoryDealGetInteger(deal, DEAL_REASON);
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

            PrintFormat("[SL_HIT] pos=%I64u deal=%I64u SLcountToday=%d",
                        pos_id, deal, g_slCountToday);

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

            PrintFormat("[TP_HIT] pos=%I64u deal=%I64u -> ladder reset (SLcountToday=0)",
                        pos_id, deal);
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

   SetupMagicAndComment();

   g_dayKey = DayKey(TimeCurrent());

   handle_rsi_m1 = iRSI(_Symbol, InpTF, InpRSIPeriod, PRICE_CLOSE);
   if(handle_rsi_m1 == INVALID_HANDLE)
   {
      Print("Failed to create M1 RSI handle");
      return INIT_FAILED;
   }

   handle_rsi_lt = iRSI(_Symbol, lt_rsi_tf, InpLTRSIPeriod, PRICE_CLOSE);
   if(handle_rsi_lt == INVALID_HANDLE)
   {
      Print("Failed to create LT RSI handle");
      return INIT_FAILED;
   }

   g_prevRSI = RSI();

   handle_ema_m1 = iMA(_Symbol, InpTF, InpEMAPeriod, 0, MODE_EMA, PRICE_CLOSE);
   if(handle_ema_m1 == INVALID_HANDLE)
   {
      Print("Failed to create M1 EMA handle");
      return INIT_FAILED;
   }

   handle_ema_lt = iMA(_Symbol, lt_ema_tf, lt_ema_period, 0, MODE_EMA, PRICE_CLOSE);
   if(handle_ema_lt == INVALID_HANDLE)
   {
      Print("Failed to create LT EMA handle");
      return INIT_FAILED;
   }

   handle_atr = iATR(_Symbol, atr_tf, InpATRPeriod);

   if(InpUseADXWilder)
      handle_adx = iADXWilder(_Symbol, adx_tf, InpADXPeriod);
   else
      handle_adx = iADX(_Symbol, adx_tf, InpADXPeriod);

   if(handle_adx == INVALID_HANDLE)
   {
      Print("Failed to create ADX handle");
      return INIT_FAILED;
   }

   // force first cached news refresh on first use
   g_lastNewsCheck = 0;
   g_newsBlocked   = false;

   if(InpUseNewsFilter && !IsBacktest())
   {
      datetime now = TimeTradeServer();
      if(now <= 0) now = TimeCurrent();

      MqlCalendarValue tmp[];
      ResetLastError();
      int n = CalendarValueHistory(tmp, now, now + 3600);

      PrintFormat("[INIT][NEWS] probe_count=%d err=%d currencies=%s high_window=30 medium_window=15 refresh=%d",
                  n, GetLastError(), NewsCurrenciesCsv(),
                  InpNewsRefreshSeconds);
   }
   else if(IsBacktest())
   {
      Print("[INIT][NEWS] disabled in Strategy Tester");
   }

   PrintFormat("[INIT] TF=%d Magic=%I64u Comment=%s MaxAttempts=%d BaseFrac=%.6f ATRperiod=%d use_atr_sl=%d ADXmax=%.2f use_adx_wilder=%d ATRband=[%.5f, %.5f] EMADirOn=%d slopeBars=%d flatEpsFrac=%.6f NewsFilter=%d",
               (int)InpTF, InpMagic, InpOrderComment, InpMaxSLPerDay, InpBaseLotBalanceFrac, InpATRPeriod, (int)use_atr_sl,
               InpADXMax, (int)InpUseADXWilder, InpATRMinFrac, InpATRMaxFrac, (int)InpUseEMADirFilter,
               lt_ema_slope_bars, InpFlatEpsFrac, (int)InpUseNewsFilter);

   return INIT_SUCCEEDED;
}

double OnTester()
{
   return -TesterStatistics(STAT_BALANCE_DDREL_PERCENT);
}

void OnTick()
{
   ResetDailyIfNeeded();
   UpdateFromHistory();
   EnforceMaxHoldingTime();

   if(g_haltedToday) return;
   if(!SpreadOk()) return;
   if(restrict_trading()) return;

   if(HaveMyPosition()) return;

   if(!RegimeOK()) return;

   // block new entries around configured news windows using cached refresh
   if(NewsBlockActiveCached()) return;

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

   if(g_waitSignalAfterSL)
   {
      if(!(buySignal || sellSignal))
      {
         g_prevRSI = rsi;
         return;
      }
   }

   if(!TimeGateOk())
   {
      g_prevRSI = rsi;
      return;
   }

   double lot = LadderLot();
   if(lot <= 0.0) return;

   if(bid < ema && buySignal && DirectionAllowed(+1))
   {
      PrintFormat("prev rsi %f current rsi %f ema %f", g_prevRSI, rsi, ema);
      if(OpenWithSLTP(+1, lot))
      {
         g_waitSignalAfterSL = false;
         g_seenOversold = false;
         g_seenOverbought = false;
      }
   }
   else if(ask > ema && sellSignal && DirectionAllowed(-1))
   {
      PrintFormat("prev rsi %f current rsi %f ema %f", g_prevRSI, rsi, ema);
      if(OpenWithSLTP(-1, lot))
      {
         g_waitSignalAfterSL = false;
         g_seenOversold = false;
         g_seenOverbought = false;
      }
   }

   g_prevRSI = rsi;
}

void OnDeinit(const int reason)
{
   if(handle_atr    != INVALID_HANDLE) IndicatorRelease(handle_atr);
   if(handle_rsi_m1 != INVALID_HANDLE) IndicatorRelease(handle_rsi_m1);
   if(handle_rsi_lt != INVALID_HANDLE) IndicatorRelease(handle_rsi_lt);
   if(handle_ema_m1 != INVALID_HANDLE) IndicatorRelease(handle_ema_m1);
   if(handle_ema_lt != INVALID_HANDLE) IndicatorRelease(handle_ema_lt);
   if(handle_adx    != INVALID_HANDLE) IndicatorRelease(handle_adx);
}