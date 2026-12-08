//+------------------------------------------------------------------+
//| GoldlineMeanRev.mq5                                              |
//| 区间均值回归: goldline `strategy: meanrev` 的 MT5 版本           |
//+------------------------------------------------------------------+
//
// 用法: 把本文件放进 MT5 的 MQL5/Experts 目录，用 MetaEditor 编译 (F7)，
// 然后在策略测试器里选品种 (例如 BTCUSD、XAUUSD)，建议用
// "基于真实报价的每个报价"，日期范围至少几个月。
//
// 规则和 goldline 一致 (指标算法是逐行移植的):
//   1. 每根 InpTF (默认 M1) K 线收盘时判断是不是震荡，全部满足才准备入场:
//      ADX < 20 且 3 根内没升超过 1 点、效率比 < 0.3、大周期 (默认 M5) ADX < 25、
//      布林带宽不在最近 400 根里最窄的 10%、3 根内没扩张超过 20%、成交量 z 值 <= 3、
//      最后一根振幅 <= 2 倍 ATR、不在资金费率结算前后、平仓后已过冷却期、
//      ATR/价格 在 [InpATRMinPct, InpATRMaxPct] 内。
//   2. 入场价: 买 = min(布林下轨, VWAP - 1σ, 收盘价 × (1 - 0.05%))，卖反过来；
//      到中轨不足 InpMinEdge (默认 0.05%) 不做。价格一碰到入场价就市价成交 (和 goldline 的
//      TAKE_PROFIT_MARKET 入场一样)，买看 Ask，卖看 Bid。
//   3. 止损: 入场价外 1 倍 ATR，作为持仓的 SL 挂在服务器上。
//      止盈: 中轨 (至少离开仓价 min_tp)，作为持仓的 TP，每根 K 线跟着中轨移动。
//      时间止损: 持有 InpMaxHoldBars (默认 45) 根 K 线还没回到中轨，收盘市价平仓。
//      震荡结束: ADX > 25 或收盘越过 3σ (对持仓不利的方向)，收盘市价平仓。
//   4. 风控: 当天 (UTC) 亏损平仓 InpDailyMaxLosses 次后不再开仓；
//      可选 BTC 过滤: InpBTCSymbol 在 InpBTCBars 根内 (或本根内) 跌超 InpBTCMove 时不开多，
//      涨超时不开空。
//
// 和 goldline 的差别:
//   - 一个 EA 只交易挂载的那个品种，同时最多一个持仓；goldline 的 max_per_side
//     (多个品种合计) 在这里没有意义。
//   - 成交量默认用 tick 成交量 (CFD 品种一般没有真实成交量)，VWAP 和成交量过滤会和
//     币安的数据有出入。
//   - 默认参数是按黄金 M1 交易、M5 做大周期调的 (goldline 是币安 M5/H1)：
//     InpMinEdge、InpATRMinPct、InpEntryOffset、InpMinTP 按黄金的点差缩小，
//     按根数算的 InpBWLookback、InpMaxHoldBars 相应放大；平仓后的冷却期默认关掉。
//     资金费率过滤默认关闭；交易永续合约时把 InpFundingAvoidMin 设 10，
//     并把 InpServerUTCOffset 填对。
//   - 手数按 InpRiskMoney / (止损距离的亏损/手) 算，名义价值按 合约大小 × 价格，
//     假设账户货币就是报价货币 (USD 账户交易 XXXUSD 品种)。
//   - 每日亏损次数按平仓成交的 盈亏 + 手续费 + 隔夜利息 算。

#property copyright "goldline"
#property version   "1.00"
#property description "区间均值回归 (goldline strategy: meanrev)"

#include <Trade/Trade.mqh>

input group "周期"
input ENUM_TIMEFRAMES InpTF      = PERIOD_M1; // 交易周期
input ENUM_TIMEFRAMES InpHTF     = PERIOD_M5; // 大周期 (只用来算 ADX)
input int             InpHistory = 499;       // 每次计算用多少根已收盘 K 线 (和 goldline 的 history 一致)

input group "方向与仓位"
input bool   InpLong        = true;   // 做多
input bool   InpShort       = true;   // 做空
input double InpRiskMoney   = 20;     // 每单打到止损大约亏多少 (账户货币)，0 = 按最大名义价值开
input double InpMaxNotional = 10000;  // 单笔最大名义价值 (账户货币)
input double InpFixedLots   = 0;      // > 0 时固定手数，忽略上面两项
input double InpFallbackSL  = 0.004;  // 算不出止损距离时，按这个比例算手数

input group "ATR 过滤"
input int    InpATRPeriod = 14;
input double InpATRMinPct = 0.0001;   // ATR/价格 低于它不开新仓 (M1 黄金的 ATR 常在 0.01%~0.03%)
input double InpATRMaxPct = 0.005;    // ATR/价格 高于它不开新仓

input group "布林带"
input int    InpBBPeriod = 20;
input double InpBBMult   = 2.0;

input group "震荡判断"
input int    InpADXPeriod       = 14;
input double InpADXMax          = 20;
input int    InpADXRiseBars     = 3;    // 0 = 不检查 ADX 上升
input double InpADXRise         = 1;    // ADX 在 InpADXRiseBars 根内最多升几点
input int    InpERPeriod        = 20;
input double InpERMax           = 0.3;
input double InpHTFADXMax       = 25;   // 0 = 不检查大周期
input int    InpBWLookback      = 400;  // 约 6.7 小时 (M1)
input double InpBWMinPct        = 0.1;  // 带宽排在最窄的这个比例里不做
input int    InpBWExpandBars    = 3;
input double InpBWExpandMax     = 0.2;  // 带宽在 InpBWExpandBars 根内扩张超过这个比例不做
input double InpVolZMax         = 3;    // 0 = 不检查成交量
input double InpKnifeATR        = 2;    // 0 = 不检查振幅
input int    InpFundingAvoidMin = 0;    // 资金费率结算前后几分钟不开仓，0 = 不检查 (黄金没有资金费率；永续合约设 10)
input int    InpCooldownBars    = 0;    // 平仓后几根 K 线不开仓，0 = 不等 (平仓后马上可以再开)

input group "入场"
input bool   InpVWAP        = true;
input double InpVWAPMult    = 1;
input double InpEntryOffset = 0.0001; // 入场价至少离收盘价这么远
input double InpMinEdge     = 0.0005; // 入场价到中轨至少这么远 (占价格的比例)，至少是点差+手续费的 3 倍

input group "出场"
input double InpStopATR     = 1;      // 止损 = 入场价外几倍 ATR
input double InpMinTP       = 0.0002; // 止盈至少离开仓价这么远
input int    InpMaxHoldBars = 45;     // 0 = 不做时间止损
input double InpExitADX     = 25;     // 0 = 不检查
input double InpExitSigma   = 3;      // 0 = 不检查

input group "风控"
input string InpBTCSymbol      = "";     // BTC 过滤用的品种名 (例如 BTCUSD)，空 = 不用
input double InpBTCMove        = 0.005;
input int    InpBTCBars        = 3;
input int    InpDailyMaxLosses = 5;      // 0 = 不限

input group "其它"
input int    InpServerUTCOffset = 0;     // 服务器时间比 UTC 快几小时 (很多经纪商是 2 或 3)
input bool   InpRealVolume      = false; // 用真实成交量 (没有时自动用 tick 成交量)
input long   InpMagic           = 20261208;
input int    InpDeviation       = 50;    // 市价单允许的滑点 (点)

CTrade   trade;
datetime gBarTime = 0;

bool   gBuyArmed = false, gSellArmed = false;
double gBuyPrice = 0, gBuyStop = 0, gSellPrice = 0, gSellStop = 0;
double gMid = -1, gUpper = -1, gLower = -1;
double gADX = -1, gER = -1, gHTFADX = -1, gBWPct = -1, gATRPct = -1;
string gWhy = "";

// 统计 (测试结束时打印到日志): 每根 K 线收盘时不开仓的原因
string gStatKeys[];
int    gStatCounts[];
int    gBars = 0, gArmedBars = 0, gArmedSides = 0, gVWAPFarther = 0;
int    gTouched = 0, gOpened = 0, gBTCBlocked = 0;
double gDistSum = 0; // 入场价离收盘价的距离 (%) 之和

void Stat(string key)
{
   int n = ArraySize(gStatKeys);
   for(int i = 0; i < n; i++)
      if(gStatKeys[i] == key)
        {
         gStatCounts[i]++;
         return;
        }
   ArrayResize(gStatKeys, n + 1);
   ArrayResize(gStatCounts, n + 1);
   gStatKeys[n] = key;
   gStatCounts[n] = 1;
}

// 原因去掉数字部分，用来归类，例如 "ADX 23.1 ≥ 20" → "ADX"
string Category(string why)
{
   int n = StringLen(why), cut = n;
   for(int i = 0; i < n; i++)
     {
      ushort c = StringGetCharacter(why, i);
      if(c >= '0' && c <= '9')
        {
         cut = i;
         break;
        }
     }
   string s = StringSubstr(why, 0, cut);
   while(StringLen(s) > 0)
     {
      ushort c = StringGetCharacter(s, StringLen(s) - 1);
      if(c == ' ' || c == '(' || c == ':' || c == '-')
         s = StringSubstr(s, 0, StringLen(s) - 1);
      else
         break;
     }
   return s;
}

//+------------------------------------------------------------------+
//| 指标 (和 goldline strategy/meanrev.go 一致；-1 表示算不出)        |
//+------------------------------------------------------------------+
double Vol(const MqlRates &r)
{
   if(InpRealVolume && r.real_volume > 0)
      return (double)r.real_volume;
   return (double)r.tick_volume;
}

// 简单均线和总体标准差
void Bollinger(const double &v[], int period, double &mid[], double &sd[])
{
   int n = ArraySize(v);
   ArrayResize(mid, n);
   ArrayResize(sd, n);
   for(int i = 0; i < n; i++)
     {
      if(i + 1 < period)
        {
         mid[i] = -1;
         sd[i] = -1;
         continue;
        }
      double s = 0;
      for(int j = i + 1 - period; j <= i; j++)
         s += v[j];
      double mean = s / period, ss = 0;
      for(int j = i + 1 - period; j <= i; j++)
         ss += (v[j] - mean) * (v[j] - mean);
      mid[i] = mean;
      sd[i] = MathSqrt(ss / period);
     }
}

// Wilder ADX
void SeriesADX(const MqlRates &b[], int period, double &out[])
{
   int n = ArraySize(b);
   ArrayResize(out, n);
   ArrayInitialize(out, -1);
   if(n < 2 * period + 1)
      return;
   double p = period, trS = 0, pS = 0, mS = 0, adx = 0;
   int dxs = 0;
   for(int i = 1; i < n; i++)
     {
      double h = b[i].high, l = b[i].low, pc = b[i - 1].close;
      double up = h - b[i - 1].high, dn = b[i - 1].low - l;
      double pdm = 0, mdm = 0;
      if(up > dn && up > 0)
         pdm = up;
      if(dn > up && dn > 0)
         mdm = dn;
      double tr = MathMax(h - l, MathMax(MathAbs(h - pc), MathAbs(l - pc)));
      if(i <= period)
        {
         trS += tr;
         pS += pdm;
         mS += mdm;
         if(i < period)
            continue;
        }
      else
        {
         trS = trS - trS / p + tr;
         pS = pS - pS / p + pdm;
         mS = mS - mS / p + mdm;
        }
      double dx = 0;
      if(trS > 0)
        {
         double pdi = 100 * pS / trS, mdi = 100 * mS / trS;
         if(pdi + mdi > 0)
            dx = 100 * MathAbs(pdi - mdi) / (pdi + mdi);
        }
      dxs++;
      if(dxs < period)
         adx += dx;
      else
         if(dxs == period)
           {
            adx = (adx + dx) / p;
            out[i] = adx;
           }
         else
           {
            adx = (adx * (p - 1) + dx) / p;
            out[i] = adx;
           }
     }
}

// ATR: 真实波幅的简单均线 (goldline 用的 cinar/indicator 也是 SMA)
void SeriesATR(const MqlRates &b[], int period, double &out[])
{
   int n = ArraySize(b);
   ArrayResize(out, n);
   ArrayInitialize(out, -1);
   double tr[];
   ArrayResize(tr, n);
   ArrayInitialize(tr, 0);
   for(int i = 1; i < n; i++)
     {
      double h = b[i].high, l = b[i].low, pc = b[i - 1].close;
      tr[i] = MathMax(h - l, MathMax(MathAbs(h - pc), MathAbs(l - pc)));
     }
   for(int i = period; i < n; i++)
     {
      double s = 0;
      for(int j = i - period + 1; j <= i; j++)
         s += tr[j];
      out[i] = s / period;
     }
}

// Kaufman 效率比: |净变化| / 变化绝对值之和
double EfficiencyRatio(const double &v[], int period)
{
   int n = ArraySize(v);
   if(n <= period)
      return -1;
   double path = 0;
   for(int i = n - period; i < n; i++)
      path += MathAbs(v[i] - v[i - 1]);
   if(path == 0)
      return 0;
   return MathAbs(v[n - 1] - v[n - 1 - period]) / path;
}

// 服务器时间 t 所在 UTC 日的 0 点 (服务器时间)
datetime UTCDayStart(datetime t)
{
   long off = (long)InpServerUTCOffset * 3600;
   return (datetime)((((long)t - off) / 86400) * 86400 + off);
}

// 当日 (UTC) VWAP 和成交量加权标准差；当日 K 线少于 minBars 时从前一天算起
bool VWAP(const MqlRates &b[], int minBars, double &vw, double &vsd)
{
   int n = ArraySize(b);
   if(n == 0)
      return false;
   datetime anchor = UTCDayStart(b[n - 1].time);
   int from = n;
   while(from > 0 && b[from - 1].time >= anchor)
      from--;
   if(n - from < minBars)
     {
      anchor -= 86400;
      while(from > 0 && b[from - 1].time >= anchor)
         from--;
     }
   double sv = 0, spv = 0;
   for(int i = from; i < n; i++)
     {
      double tp = (b[i].high + b[i].low + b[i].close) / 3;
      sv += Vol(b[i]);
      spv += Vol(b[i]) * tp;
     }
   if(sv <= 0)
      return false;
   vw = spv / sv;
   double ss = 0;
   for(int i = from; i < n; i++)
     {
      double tp = (b[i].high + b[i].low + b[i].close) / 3;
      ss += Vol(b[i]) * (tp - vw) * (tp - vw);
     }
   vsd = MathSqrt(ss / sv);
   return true;
}

// 最后一个值在之前 lookback 个值里的分位 (0..1)
double Rank(const double &v[], int lookback)
{
   int n = ArraySize(v);
   double last = v[n - 1];
   if(lookback <= 0 || last < 0)
      return -1;
   int below = 0, total = 0;
   for(int i = MathMax(0, n - 1 - lookback); i < n - 1; i++)
     {
      if(v[i] < 0)
         continue;
      total++;
      if(v[i] < last)
         below++;
     }
   if(total < lookback / 2)
      return -1;
   return (double)below / total;
}

// 最后一根成交量相对前 period 根的 z 值
double VolumeZ(const MqlRates &b[], int period)
{
   int n = ArraySize(b);
   if(n <= period)
      return 0;
   double s = 0, ss = 0;
   for(int i = n - 1 - period; i < n - 1; i++)
      s += Vol(b[i]);
   double mean = s / period;
   for(int i = n - 1 - period; i < n - 1; i++)
      ss += (Vol(b[i]) - mean) * (Vol(b[i]) - mean);
   double sd = MathSqrt(ss / period);
   if(sd == 0)
      return 0;
   return (Vol(b[n - 1]) - mean) / sd;
}

// 是否在资金费率结算 (UTC 0/8/16 点) 前后 minutes 分钟内
bool NearFunding(datetime t, int minutes)
{
   long u = (long)t - (long)InpServerUTCOffset * 3600;
   long since = u % (8 * 3600);
   long d = (long)minutes * 60;
   return since < d || 8 * 3600 - since < d;
}

// 止盈: 中轨，但至少离开仓价 InpMinTP
double Target(int side, double entry, double mid)
{
   double floor = entry * (1 + side * InpMinTP);
   if(mid <= 0)
      return floor;
   return side > 0 ? MathMax(mid, floor) : MathMin(mid, floor);
}

//+------------------------------------------------------------------+
//| 持仓、历史、手数                                                  |
//+------------------------------------------------------------------+
bool GetPosition(ulong &ticket, int &side, double &entry, double &sl, double &tp, datetime &opened)
{
   for(int i = PositionsTotal() - 1; i >= 0; i--)
     {
      ulong t = PositionGetTicket(i);
      if(t == 0)
         continue;
      if(PositionGetString(POSITION_SYMBOL) != _Symbol || PositionGetInteger(POSITION_MAGIC) != InpMagic)
         continue;
      ticket = t;
      side = PositionGetInteger(POSITION_TYPE) == POSITION_TYPE_BUY ? 1 : -1;
      entry = PositionGetDouble(POSITION_PRICE_OPEN);
      sl = PositionGetDouble(POSITION_SL);
      tp = PositionGetDouble(POSITION_TP);
      opened = (datetime)PositionGetInteger(POSITION_TIME);
      return true;
     }
   return false;
}

bool HasPosition()
{
   ulong t;
   int s;
   double e, sl, tp;
   datetime o;
   return GetPosition(t, s, e, sl, tp, o);
}

// 最近一次平仓时间，和当天 (UTC) 亏损平仓的次数 (按持仓去重)
void ExitStats(datetime &lastExit, int &lossesToday)
{
   lastExit = 0;
   lossesToday = 0;
   datetime now = TimeCurrent();
   datetime dayStart = UTCDayStart(now);
   if(!HistorySelect(now - 3 * 86400, now + 60))
      return;
   long   ids[];
   double pnls[];
   int    k = 0;
   for(int i = 0; i < HistoryDealsTotal(); i++)
     {
      ulong d = HistoryDealGetTicket(i);
      if(d == 0)
         continue;
      if(HistoryDealGetString(d, DEAL_SYMBOL) != _Symbol || HistoryDealGetInteger(d, DEAL_MAGIC) != InpMagic)
         continue;
      long e = HistoryDealGetInteger(d, DEAL_ENTRY);
      if(e != DEAL_ENTRY_OUT && e != DEAL_ENTRY_OUT_BY && e != DEAL_ENTRY_INOUT)
         continue;
      datetime t = (datetime)HistoryDealGetInteger(d, DEAL_TIME);
      if(t > lastExit)
         lastExit = t;
      if(t < dayStart)
         continue;
      double pnl = HistoryDealGetDouble(d, DEAL_PROFIT) + HistoryDealGetDouble(d, DEAL_COMMISSION) + HistoryDealGetDouble(d, DEAL_SWAP);
      long id = HistoryDealGetInteger(d, DEAL_POSITION_ID);
      int j = 0;
      while(j < k && ids[j] != id)
         j++;
      if(j == k)
        {
         k++;
         ArrayResize(ids, k);
         ArrayResize(pnls, k);
         ids[j] = id;
         pnls[j] = 0;
        }
      pnls[j] += pnl;
     }
   for(int j = 0; j < k; j++)
      if(pnls[j] < 0)
         lossesToday++;
}

// 手数: 止损时亏 InpRiskMoney，名义价值最多 InpMaxNotional
double CalcLots(double price, double stop)
{
   double vmin = SymbolInfoDouble(_Symbol, SYMBOL_VOLUME_MIN);
   double vmax = SymbolInfoDouble(_Symbol, SYMBOL_VOLUME_MAX);
   double step = SymbolInfoDouble(_Symbol, SYMBOL_VOLUME_STEP);
   double lots;
   if(InpFixedLots > 0)
      lots = InpFixedLots;
   else
     {
      double cs = SymbolInfoDouble(_Symbol, SYMBOL_TRADE_CONTRACT_SIZE);
      double tv = SymbolInfoDouble(_Symbol, SYMBOL_TRADE_TICK_VALUE);
      double ts = SymbolInfoDouble(_Symbol, SYMBOL_TRADE_TICK_SIZE);
      lots = (cs > 0 && price > 0) ? InpMaxNotional / (cs * price) : vmax;
      if(InpRiskMoney > 0 && tv > 0 && ts > 0)
        {
         double dist = MathAbs(price - stop);
         if(dist <= 0)
            dist = price * InpFallbackSL;
         lots = MathMin(lots, InpRiskMoney / (dist / ts * tv));
        }
     }
   if(step <= 0)
      step = vmin;
   lots = MathFloor(lots / step + 1e-9) * step;
   if(lots < vmin)
      return 0;
   int digits = (int)MathMax(0, MathRound(-MathLog10(step)));
   return NormalizeDouble(MathMin(lots, vmax), digits);
}

// BTC 过滤: 1 = 暂停买 (BTC 急跌)，-1 = 暂停卖 (急涨)，0 = 不限
int BTCBlock()
{
   if(InpBTCSymbol == "" || InpBTCMove <= 0 || InpBTCBars <= 0)
      return 0;
   double c[];
   ArraySetAsSeries(c, false);
   if(CopyClose(InpBTCSymbol, InpTF, 1, InpBTCBars + 1, c) < InpBTCBars + 1)
      return 0;
   double last = c[InpBTCBars];
   double px = SymbolInfoDouble(InpBTCSymbol, SYMBOL_BID);
   if(last <= 0 || px <= 0)
      return 0;
   double barMove = last / c[0] - 1, tickMove = px / last - 1;
   if(barMove <= -InpBTCMove || tickMove <= -InpBTCMove)
      return 1;
   if(barMove >= InpBTCMove || tickMove >= InpBTCMove)
      return -1;
   return 0;
}

//+------------------------------------------------------------------+
//| 下单                                                              |
//+------------------------------------------------------------------+
void ClosePos(ulong ticket, string why)
{
   if(trade.PositionClose(ticket, InpDeviation))
      PrintFormat("%s 市价平仓: %s", _Symbol, why);
   else
      PrintFormat("%s 市价平仓失败 (%s): %u %s", _Symbol, why, trade.ResultRetcode(), trade.ResultRetcodeDescription());
}

// 止盈跟随中轨；价格已到止盈就市价平仓
void UpdateTP(ulong ticket, int side, double sl, double tp, double target)
{
   double t = NormalizeDouble(target, _Digits);
   double px = side > 0 ? SymbolInfoDouble(_Symbol, SYMBOL_BID) : SymbolInfoDouble(_Symbol, SYMBOL_ASK);
   if(side * (px - t) >= 0)
     {
      ClosePos(ticket, StringFormat("价格 %s 已到止盈 %s", DoubleToString(px, _Digits), DoubleToString(t, _Digits)));
      return;
     }
   if(MathAbs(tp - t) < _Point / 2)
      return;
   if(!trade.PositionModify(ticket, sl, t))
      PrintFormat("%s 改止盈失败: %u %s", _Symbol, trade.ResultRetcode(), trade.ResultRetcodeDescription());
   else
      if(tp > 0)
         PrintFormat("%s 止盈跟随中轨 %s → %s", _Symbol, DoubleToString(tp, _Digits), DoubleToString(t, _Digits));
}

void Enter(int side, double px)
{
   gTouched++;
   double lvl = side > 0 ? gBuyPrice : gSellPrice;
   double stop = side > 0 ? gBuyStop : gSellStop;
   gBuyArmed = false; // 每根 K 线最多开一次
   gSellArmed = false;
   double lots = CalcLots(lvl, stop);
   if(lots <= 0)
     {
      PrintFormat("%s 不开仓: 手数低于最小手数", _Symbol);
      return;
     }
   double sl = NormalizeDouble(stop, _Digits);
   double tp = NormalizeDouble(Target(side, px, gMid), _Digits);
   if(side * (px - sl) <= 0 || side * (tp - px) <= 0)
     {
      PrintFormat("%s 不开仓: 价格 %s 已越过止损或止盈", _Symbol, DoubleToString(px, _Digits));
      return;
     }
   bool ok = side > 0 ? trade.Buy(lots, _Symbol, 0, sl, tp, "meanrev")
                      : trade.Sell(lots, _Symbol, 0, sl, tp, "meanrev");
   if(!ok)
     {
      PrintFormat("%s 开仓失败: %u %s", _Symbol, trade.ResultRetcode(), trade.ResultRetcodeDescription());
      return;
     }
   gOpened++;
   PrintFormat("%s 开%s %.2f 手 @ %s (入场价 %s)，止损 %s，止盈(中轨) %s",
               _Symbol, side > 0 ? "多" : "空", lots, DoubleToString(trade.ResultPrice(), _Digits),
               DoubleToString(lvl, _Digits), DoubleToString(sl, _Digits), DoubleToString(tp, _Digits));
}

//+------------------------------------------------------------------+
//| 每根 K 线收盘                                                     |
//+------------------------------------------------------------------+
string RangeFilter(const MqlRates &b[], const double &adx[], const double &bw[], double atr, datetime lastExit)
{
   int n = ArraySize(b);
   int iv = PeriodSeconds(InpTF);
   datetime now = b[n - 1].time + iv;
   if(gADX >= InpADXMax)
      return StringFormat("ADX %.1f ≥ %g", gADX, InpADXMax);
   if(InpADXRiseBars > 0 && n > InpADXRiseBars && adx[n - 1 - InpADXRiseBars] >= 0 &&
      adx[n - 1] - adx[n - 1 - InpADXRiseBars] > InpADXRise)
      return StringFormat("ADX 上升中 (%d 根升了 %.1f)", InpADXRiseBars, adx[n - 1] - adx[n - 1 - InpADXRiseBars]);
   if(gER < 0 || gER >= InpERMax)
      return StringFormat("效率比 %.2f ≥ %g", gER, InpERMax);
   if(InpHTFADXMax > 0 && (gHTFADX < 0 || gHTFADX >= InpHTFADXMax))
      return StringFormat("大周期 ADX %.1f ≥ %g", gHTFADX, InpHTFADXMax);
   if(InpBWLookback > 0 && gBWPct >= 0 && gBWPct < InpBWMinPct)
      return "带宽处于收窄末端 (可能要突破)";
   if(InpBWExpandBars > 0 && n > InpBWExpandBars && bw[n - 1 - InpBWExpandBars] >= 0 &&
      bw[n - 1] > bw[n - 1 - InpBWExpandBars] * (1 + InpBWExpandMax))
      return "带宽正在扩张";
   if(InpVolZMax > 0 && VolumeZ(b, InpBBPeriod) > InpVolZMax)
      return "成交量异常放大";
   if(InpKnifeATR > 0 && b[n - 1].high - b[n - 1].low > InpKnifeATR * atr)
      return "最后一根 K 线振幅过大";
   if(InpFundingAvoidMin > 0 && NearFunding(now, InpFundingAvoidMin))
      return "资金费率结算前后";
   if(InpCooldownBars > 0 && lastExit > 0 && now < lastExit + InpCooldownBars * iv)
      return "平仓后冷却中";
   return "";
}

void OnBar()
{
   ComputeBar();
   gBars++;
   Stat(Category(gWhy));
   if(gBuyArmed || gSellArmed)
      gArmedBars++;
}

void ComputeBar()
{
   gBuyArmed = false;
   gSellArmed = false;
   gMid = gUpper = gLower = gADX = gER = gHTFADX = gBWPct = gATRPct = -1;

   MqlRates b[];
   ArraySetAsSeries(b, false);
   int n = CopyRates(_Symbol, InpTF, 1, InpHistory, b);
   if(n < InpBBPeriod + 2)
     {
      gWhy = "K 线不够";
      return;
     }
   double cl[];
   ArrayResize(cl, n);
   for(int i = 0; i < n; i++)
      cl[i] = b[i].close;
   double mid[], sd[], adx[], atr[];
   Bollinger(cl, InpBBPeriod, mid, sd);
   SeriesADX(b, InpADXPeriod, adx);
   SeriesATR(b, InpATRPeriod, atr);
   if(mid[n - 1] < 0 || adx[n - 1] < 0 || atr[n - 1] < 0)
     {
      gWhy = "K 线不够";
      return;
     }
   double m = mid[n - 1], d = sd[n - 1], close = b[n - 1].close, a = atr[n - 1];
   gMid = m;
   gUpper = m + InpBBMult * d;
   gLower = m - InpBBMult * d;
   gADX = adx[n - 1];
   gER = EfficiencyRatio(cl, InpERPeriod);
   gATRPct = a / close;
   if(InpHTFADXMax > 0)
     {
      MqlRates h[];
      ArraySetAsSeries(h, false);
      int hn = CopyRates(_Symbol, InpHTF, 1, InpHistory, h);
      if(hn > 0)
        {
         double ha[];
         SeriesADX(h, InpADXPeriod, ha);
         gHTFADX = ha[hn - 1];
        }
     }
   double bw[];
   ArrayResize(bw, n);
   for(int i = 0; i < n; i++)
      bw[i] = (mid[i] > 0 && sd[i] >= 0) ? 2 * InpBBMult * sd[i] / mid[i] : -1;
   gBWPct = Rank(bw, InpBWLookback);

   // 有持仓: 止盈跟随中轨，检查时间止损和震荡结束
   ulong ticket;
   int side;
   double entry, sl, tp;
   datetime opened;
   if(GetPosition(ticket, side, entry, sl, tp, opened))
     {
      int iv = PeriodSeconds(InpTF), held = 0;
      for(int i = 0; i < n; i++)
         if(b[i].time + iv > opened)
            held++;
      string exitNow = "";
      if(InpMaxHoldBars > 0 && held >= InpMaxHoldBars)
         exitNow = StringFormat("时间止损: 持有 %d 根 K 线未回到中轨", held);
      else
         if(InpExitADX > 0 && gADX > InpExitADX)
            exitNow = StringFormat("震荡结束: ADX %.1f > %g", gADX, InpExitADX);
         else
            if(InpExitSigma > 0 && side * (close - (m - side * InpExitSigma * d)) < 0)
               exitNow = StringFormat("震荡结束: 收盘 %s 越过 %gσ", DoubleToString(close, _Digits), InpExitSigma);
      if(exitNow != "")
         ClosePos(ticket, exitNow);
      else
         UpdateTP(ticket, side, sl, tp, Target(side, entry, m));
      gWhy = "有持仓";
      return;
     }

   datetime lastExit;
   int losses;
   ExitStats(lastExit, losses);
   if(InpDailyMaxLosses > 0 && losses >= InpDailyMaxLosses)
     {
      gWhy = StringFormat("今天 (UTC) 已亏损平仓 %d 次，停止开仓", losses);
      return;
     }
   string why = RangeFilter(b, adx, bw, a, lastExit);
   if(why != "")
     {
      gWhy = why;
      return;
     }
   if(gATRPct < InpATRMinPct || gATRPct > InpATRMaxPct)
     {
      gWhy = StringFormat("ATR %.3f%% 不在区间", gATRPct * 100);
      return;
     }

   double buy = gLower, sell = gUpper;
   bool vwBuy = false, vwSell = false; // VWAP 把入场价推得比布林带更远
   if(InpVWAP)
     {
      double vw, vsd;
      if(VWAP(b, InpBBPeriod, vw, vsd))
        {
         vwBuy = vw - InpVWAPMult * vsd < buy;
         vwSell = vw + InpVWAPMult * vsd > sell;
         buy = MathMin(buy, vw - InpVWAPMult * vsd);
         sell = MathMax(sell, vw + InpVWAPMult * vsd);
        }
     }
   buy = MathMin(buy, close * (1 - InpEntryOffset));
   sell = MathMax(sell, close * (1 + InpEntryOffset));
   double stopDist = InpStopATR * a;
   double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK), bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   if(InpLong && (m - buy) / close >= InpMinEdge && ask > buy) // 价格已在入场价下方就不做
     {
      gBuyArmed = true;
      gBuyPrice = buy;
      gBuyStop = buy - stopDist;
     }
   if(InpShort && (sell - m) / close >= InpMinEdge && bid < sell)
     {
      gSellArmed = true;
      gSellPrice = sell;
      gSellStop = sell + stopDist;
     }
   if(gBuyArmed)
     {
      gArmedSides++;
      gDistSum += (close - gBuyPrice) / close * 100;
      if(vwBuy)
         gVWAPFarther++;
     }
   if(gSellArmed)
     {
      gArmedSides++;
      gDistSum += (gSellPrice - close) / close * 100;
      if(vwSell)
         gVWAPFarther++;
     }
   gWhy = (gBuyArmed || gSellArmed) ? "震荡中" : StringFormat("带宽太窄: 到中轨不足 %.2f%%", InpMinEdge * 100);
}

void ShowStatus()
{
   string s = StringFormat("goldline meanrev  %s %s\n", _Symbol, EnumToString(InpTF));
   s += StringFormat("布林 %s / %s / %s\n", DoubleToString(gLower, _Digits), DoubleToString(gMid, _Digits), DoubleToString(gUpper, _Digits));
   s += StringFormat("ADX %.1f  ER %.2f  大周期ADX %.1f  带宽分位 %.2f  ATR %.3f%%\n", gADX, gER, gHTFADX, gBWPct, gATRPct * 100);
   s += StringFormat("多 @ %s  空 @ %s\n", gBuyArmed ? DoubleToString(gBuyPrice, _Digits) : "-", gSellArmed ? DoubleToString(gSellPrice, _Digits) : "-");
   s += "状态: " + gWhy;
   Comment(s);
}

// 测试结束 (或 EA 移除) 时把统计打印到日志
void PrintStats()
{
   if(gBars == 0)
      return;
   PrintFormat("== meanrev 统计 (%s %s): 收盘 %d 根 K 线，震荡且有入场价 %d 根 (%.1f%%)，价格碰到入场价 %d 次，开仓 %d 次，被 BTC 过滤挡住 %d 次",
               _Symbol, EnumToString(InpTF), gBars, gArmedBars, 100.0 * gArmedBars / gBars, gTouched, gOpened, gBTCBlocked);
   if(gArmedSides > 0)
      PrintFormat("== 入场价平均离收盘价 %.3f%%；%d / %d 次是 VWAP−σ 比布林带更远 (InpVWAP=false 会让入场价更近、更容易碰到)",
                  gDistSum / gArmedSides, gVWAPFarther, gArmedSides);
   int n = ArraySize(gStatKeys);
   for(int i = 0; i < n; i++) // 按次数从多到少
      for(int j = i + 1; j < n; j++)
         if(gStatCounts[j] > gStatCounts[i])
           {
            int c = gStatCounts[i];
            gStatCounts[i] = gStatCounts[j];
            gStatCounts[j] = c;
            string k = gStatKeys[i];
            gStatKeys[i] = gStatKeys[j];
            gStatKeys[j] = k;
           }
   Print("== 每根 K 线收盘时的状态 (不开仓的原因排第一个命中的条件):");
   for(int i = 0; i < n; i++)
      PrintFormat("   %-24s %7d 根  %5.1f%%", gStatKeys[i], gStatCounts[i], 100.0 * gStatCounts[i] / gBars);
}

//+------------------------------------------------------------------+
int OnInit()
{
   if(InpBBPeriod < 2 || InpBBMult <= 0 || InpADXPeriod < 2 || InpERPeriod < 2 || InpStopATR <= 0 || InpHistory < 100)
     {
      Print("参数不对: bb_period/adx_period/er_period 至少 2，bb_mult/stop_atr 要大于 0，InpHistory 至少 100");
      return INIT_PARAMETERS_INCORRECT;
     }
   trade.SetExpertMagicNumber(InpMagic);
   trade.SetDeviationInPoints(InpDeviation);
   trade.SetTypeFillingBySymbol(_Symbol);
   if(InpBTCSymbol != "" && !SymbolSelect(InpBTCSymbol, true))
      PrintFormat("找不到 BTC 过滤品种 %s，BTC 过滤不起作用", InpBTCSymbol);
   return INIT_SUCCEEDED;
}

void OnDeinit(const int reason)
{
   PrintStats();
   Comment("");
}

void OnTick()
{
   datetime t = iTime(_Symbol, InpTF, 0);
   if(t == 0)
      return;
   if(t != gBarTime)
     {
      gBarTime = t;
      OnBar();
      ShowStatus();
     }
   if(!gBuyArmed && !gSellArmed)
      return;
   if(HasPosition())
     {
      gBuyArmed = false;
      gSellArmed = false;
      return;
     }
   int block = BTCBlock();
   if(block != 0 && ((block == 1 && gBuyArmed && SymbolInfoDouble(_Symbol, SYMBOL_ASK) <= gBuyPrice) ||
                     (block == -1 && gSellArmed && SymbolInfoDouble(_Symbol, SYMBOL_BID) >= gSellPrice)))
     {
      gBTCBlocked++; // 碰到了入场价，但 BTC 过滤挡住了；本根 K 线不再算
      if(block == 1)
         gBuyArmed = false;
      else
         gSellArmed = false;
     }
   double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK), bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   if(gBuyArmed && block != 1 && ask <= gBuyPrice)
      Enter(1, ask);
   else
      if(gSellArmed && block != -1 && bid >= gSellPrice)
         Enter(-1, bid);
}
//+------------------------------------------------------------------+
