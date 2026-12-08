﻿//+------------------------------------------------------------------+
//| GoldlineMeanRev.mq5  v2                                          |
//| 高频震荡回归: M1 上布林带 + RSI 反向，M5 判断是不是震荡           |
//+------------------------------------------------------------------+
//
// 上一版 (严格的多条件震荡判断 + 一分钟内触价入场) 保存在 GoldlineMeanRev_v1.mq5。
// 这一版的目标是单子多，所以:
//   - 震荡判断只用一个主指标: M5 的 CHOP (Choppiness Index) >= 50，
//     外加 M5 ADX < 30 防强趋势。CHOP 衡量价格在区间里来回走的程度，
//     >61.8 是明显的震荡，<38.2 是明显的趋势。
//   - 入场在 K 线收盘时判断，下一根开盘按市价进，不再要求一分钟内碰到某个价位。
//
// 规则 (每根 M1 K 线收盘时):
//   1. 过滤: 不在跳过的 UTC 小时 (默认 12、13 点: 美国数据公布)；点差 <= 0.35 倍 ATR；
//      ATR/价格 >= InpATRMinPct；M5 CHOP >= InpChopMin；M5 ADX < InpADXMax；
//      当天 (UTC) 亏损平仓次数没到上限。
//   2. 信号 (InpEntryMode):
//        0 碰带: 最低价碰到下轨、收盘在中轨下方、RSI(7) <= 30 → 买；上轨反过来卖。
//        1 收回: 最低价碰到下轨、但收盘回到下轨上方 (下影线拒绝)、RSI(7) <= 30 → 买。
//      0 的单子更多，1 更稳。
//   3. 入场: 下一根开盘市价进。当前价到中轨的距离至少 InpMinEdgeSpread 倍点差、
//      且至少 InpMinTPATR 倍 ATR，否则不做 (赚的不够成本)。
//   4. 出场:
//        止盈 = 中轨，每根 K 线跟着移动 (至少离开仓价 InpMinTPATR 倍 ATR)；
//        止损 = 开仓价外 InpSLATR 倍 ATR (固定，挂在持仓上)；
//        时间止损: 持有 InpMaxHoldBars 根 K 线；
//        震荡结束: M5 CHOP < InpExitChop 或 M5 ADX > InpExitADX，收盘市价平仓。
//   5. 同一时间最多一个持仓；平仓后下一根 K 线就可以再开。
//
// 测试结束时会在日志里打印统计: 每根 K 线收盘时的状态 (不开仓的原因) 和次数。
//
// 注意:
//   - InpServerUTCOffset 要填经纪商服务器比 UTC 快几小时 (很多是 2 或 3)，
//     跳过的时段和每日亏损次数都按 UTC 算。
//   - 手数按 InpRiskMoney / (止损距离的亏损/手) 算，名义价值最多 InpMaxNotional，
//     假设账户货币就是报价货币 (USD 账户交易 XAUUSD)。
//   - 均值回归的胜率高、单笔赚得少，点差和滑点影响很大；回测请用
//     "基于真实报价的每个报价"，并换一段没调过参数的时间验证。

#property copyright "goldline"
#property version   "2.00"
#property description "高频震荡回归 (M1 布林带 + RSI，M5 CHOP 判断震荡)"

#include <Trade/Trade.mqh>

input group "周期"
input ENUM_TIMEFRAMES InpTF  = PERIOD_M1; // 交易周期
input ENUM_TIMEFRAMES InpHTF = PERIOD_M5; // 判断震荡的周期 (CHOP、ADX)

input group "方向与仓位"
input bool   InpLong        = true;   // 做多
input bool   InpShort       = true;   // 做空
input double InpRiskMoney   = 20;     // 每单打到止损大约亏多少 (账户货币)，0 = 按最大名义价值开
input double InpMaxNotional = 10000;  // 单笔最大名义价值 (账户货币)
input double InpFixedLots   = 0;      // > 0 时固定手数，忽略上面两项

input group "信号"
input int    InpBBPeriod  = 20;
input double InpBBDev     = 2.0;
input int    InpRSIPeriod = 7;
input double InpRSILow    = 30;      // RSI 低于它才买
input double InpRSIHigh   = 70;      // RSI 高于它才卖
input int    InpEntryMode = 0;       // 0 = 碰带 (单多)，1 = 碰带后收回带内 (更稳)

input group "震荡判断 (InpHTF)"
input int    InpChopPeriod = 14;
input double InpChopMin    = 50;     // CHOP 低于它不开仓，0 = 不检查
input int    InpADXPeriod  = 14;
input double InpADXMax     = 30;     // ADX 高于它不开仓，0 = 不检查

input group "成本与波动"
input int    InpATRPeriod      = 14;
input double InpATRMinPct      = 0.0001; // ATR/价格 低于它不开仓 (太平静，赚不到点差)
input double InpMaxSpreadATR   = 0.35;   // 点差超过 ATR 的这个倍数不开仓，0 = 不检查
input double InpMinEdgeSpread  = 3;      // 到中轨的距离至少是点差的几倍
input double InpMinTPATR       = 0.3;    // 到中轨的距离至少是 ATR 的几倍 (也是止盈离开仓价的最小距离)

input group "出场"
input double InpSLATR       = 2.0;   // 止损 = 开仓价外几倍 ATR
input int    InpMaxHoldBars = 30;    // 持有几根 K 线后市价平仓，0 = 不限
input double InpExitChop    = 38.2;  // CHOP 跌破它 (变成趋势) 平仓，0 = 不检查
input double InpExitADX     = 40;    // ADX 超过它平仓，0 = 不检查

input group "风控与时段"
input int    InpDailyMaxLosses  = 8;       // 当天 (UTC) 亏损平仓几次后停止开仓，0 = 不限
input string InpSkipUTCHours    = "12,13"; // 不开新仓的 UTC 小时，逗号分隔，空 = 全天
input int    InpServerUTCOffset = 0;       // 服务器时间比 UTC 快几小时

input group "其它"
input long   InpMagic     = 20261209;
input int    InpDeviation = 30;  // 市价单允许的滑点 (点)

CTrade   trade;
int      hBands = INVALID_HANDLE, hRSI = INVALID_HANDLE, hATR = INVALID_HANDLE, hADX = INVALID_HANDLE;
datetime gBarTime = 0;
bool     gSkipHour[24];

string gWhy = "";
double gMid = 0, gUpper = 0, gLower = 0, gRSI = 0, gATR = 0, gChop = -1, gADX = -1, gSpread = 0;

// 统计
string gStatKeys[];
int    gStatCounts[];
int    gBars = 0, gTradable = 0, gSignals = 0, gOpened = 0;

//+------------------------------------------------------------------+
//| 统计                                                              |
//+------------------------------------------------------------------+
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

void PrintStats()
{
   if(gBars == 0)
      return;
   PrintFormat("== 统计 (%s %s): 收盘 %d 根 K 线，通过过滤 %d 根 (%.1f%%)，出现信号 %d 次，开仓 %d 次",
               _Symbol, EnumToString(InpTF), gBars, gTradable, 100.0 * gTradable / gBars, gSignals, gOpened);
   int n = ArraySize(gStatKeys);
   for(int i = 0; i < n; i++)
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
   Print("== 每根 K 线收盘时的状态:");
   for(int i = 0; i < n; i++)
      PrintFormat("   %-20s %7d 根  %5.1f%%", gStatKeys[i], gStatCounts[i], 100.0 * gStatCounts[i] / gBars);
}

//+------------------------------------------------------------------+
//| 工具                                                              |
//+------------------------------------------------------------------+
// 指标缓冲区里 shift 处的值，取不到时返回 EMPTY_VALUE
double Buf(int handle, int buffer, int shift)
{
   double v[];
   if(CopyBuffer(handle, buffer, shift, 1, v) != 1)
      return EMPTY_VALUE;
   return v[0];
}

int UTCHour(datetime t)
{
   long u = (long)t - (long)InpServerUTCOffset * 3600;
   return (int)((u % 86400) / 3600);
}

datetime UTCDayStart(datetime t)
{
   long off = (long)InpServerUTCOffset * 3600;
   return (datetime)((((long)t - off) / 86400) * 86400 + off);
}

// Choppiness Index: 100 × log10(Σ TR / (最高 - 最低)) / log10(n)，用 tf 上最近 n 根已收盘的 K 线
double Chop(ENUM_TIMEFRAMES tf, int n)
{
   MqlRates r[];
   ArraySetAsSeries(r, false);
   if(n < 2 || CopyRates(_Symbol, tf, 1, n + 1, r) != n + 1)
      return -1;
   double sum = 0, hh = r[1].high, ll = r[1].low;
   for(int i = 1; i <= n; i++)
     {
      double pc = r[i - 1].close;
      sum += MathMax(r[i].high, pc) - MathMin(r[i].low, pc);
      hh = MathMax(hh, r[i].high);
      ll = MathMin(ll, r[i].low);
     }
   if(hh - ll <= 0 || sum <= 0)
      return -1;
   return 100 * MathLog10(sum / (hh - ll)) / MathLog10(n);
}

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

// 当天 (UTC) 亏损平仓的次数，按持仓去重，盈亏含手续费和隔夜利息
int LossesToday()
{
   datetime now = TimeCurrent();
   datetime dayStart = UTCDayStart(now);
   if(!HistorySelect(dayStart, now + 60))
      return 0;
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
   int losses = 0;
   for(int j = 0; j < k; j++)
      if(pnls[j] < 0)
         losses++;
   return losses;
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
      double dist = MathAbs(price - stop);
      if(InpRiskMoney > 0 && tv > 0 && ts > 0 && dist > 0)
         lots = MathMin(lots, InpRiskMoney / (dist / ts * tv));
     }
   if(step <= 0)
      step = vmin;
   lots = MathFloor(lots / step + 1e-9) * step;
   if(lots < vmin)
      return 0;
   int digits = (int)MathMax(0, MathRound(-MathLog10(step)));
   return NormalizeDouble(MathMin(lots, vmax), digits);
}

void ClosePos(ulong ticket, string why)
{
   if(trade.PositionClose(ticket, InpDeviation))
      PrintFormat("%s 市价平仓: %s", _Symbol, why);
   else
      PrintFormat("%s 市价平仓失败 (%s): %u %s", _Symbol, why, trade.ResultRetcode(), trade.ResultRetcodeDescription());
}

//+------------------------------------------------------------------+
//| 每根 K 线收盘                                                     |
//+------------------------------------------------------------------+
// 有持仓: 时间止损、震荡结束，否则止盈跟随中轨
void ManagePosition(ulong ticket, int side, double entry, double sl, double tp, datetime opened)
{
   int held = iBarShift(_Symbol, InpTF, opened, false); // 开仓后已收盘的 K 线数
   string why = "";
   if(InpMaxHoldBars > 0 && held >= InpMaxHoldBars)
      why = StringFormat("时间止损: 持有 %d 根 K 线", held);
   else
      if(InpExitChop > 0 && gChop >= 0 && gChop < InpExitChop)
         why = StringFormat("震荡结束: CHOP %.1f < %g", gChop, InpExitChop);
      else
         if(InpExitADX > 0 && gADX >= 0 && gADX > InpExitADX)
            why = StringFormat("震荡结束: ADX %.1f > %g", gADX, InpExitADX);
   if(why != "")
     {
      ClosePos(ticket, why);
      return;
     }
   double minDist = InpMinTPATR * gATR;
   double target = side > 0 ? MathMax(gMid, entry + minDist) : MathMin(gMid, entry - minDist);
   target = NormalizeDouble(target, _Digits);
   double px = side > 0 ? SymbolInfoDouble(_Symbol, SYMBOL_BID) : SymbolInfoDouble(_Symbol, SYMBOL_ASK);
   if(side * (px - target) >= 0)
     {
      ClosePos(ticket, StringFormat("价格 %s 已到止盈 %s", DoubleToString(px, _Digits), DoubleToString(target, _Digits)));
      return;
     }
   if(MathAbs(tp - target) < _Point / 2)
      return;
   if(!trade.PositionModify(ticket, sl, target))
      PrintFormat("%s 改止盈失败: %u %s", _Symbol, trade.ResultRetcode(), trade.ResultRetcodeDescription());
}

void ComputeBar()
{
   gMid = Buf(hBands, 0, 1);
   gUpper = Buf(hBands, 1, 1);
   gLower = Buf(hBands, 2, 1);
   gRSI = Buf(hRSI, 0, 1);
   gATR = Buf(hATR, 0, 1);
   gChop = (InpChopMin > 0 || InpExitChop > 0) ? Chop(InpHTF, InpChopPeriod) : -1;
   gADX = -1;
   if(InpADXMax > 0 || InpExitADX > 0)
     {
      double a = Buf(hADX, 0, 1);
      if(a != EMPTY_VALUE)
         gADX = a;
     }
   MqlRates r[];
   ArraySetAsSeries(r, true);
   if(gMid == EMPTY_VALUE || gUpper == EMPTY_VALUE || gLower == EMPTY_VALUE || gRSI == EMPTY_VALUE ||
      gATR == EMPTY_VALUE || gATR <= 0 || CopyRates(_Symbol, InpTF, 1, 1, r) != 1)
     {
      gWhy = "指标还没准备好";
      return;
     }
   double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK), bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   gSpread = ask - bid;

   ulong ticket;
   int side;
   double entry, sl, tp;
   datetime opened;
   if(GetPosition(ticket, side, entry, sl, tp, opened))
     {
      ManagePosition(ticket, side, entry, sl, tp, opened);
      gWhy = "有持仓";
      return;
     }

   // 过滤
   double close = r[0].close;
   if(gSkipHour[UTCHour(TimeCurrent())])
     {
      gWhy = "跳过的时段";
      return;
     }
   if(InpMaxSpreadATR > 0 && gSpread > InpMaxSpreadATR * gATR)
     {
      gWhy = "点差太大";
      return;
     }
   if(gATR / close < InpATRMinPct)
     {
      gWhy = "波动太小";
      return;
     }
   if(InpChopMin > 0 && (gChop < 0 || gChop < InpChopMin))
     {
      gWhy = "不是震荡 (CHOP)";
      return;
     }
   if(InpADXMax > 0 && (gADX < 0 || gADX >= InpADXMax))
     {
      gWhy = "趋势太强 (ADX)";
      return;
     }
   if(InpDailyMaxLosses > 0 && LossesToday() >= InpDailyMaxLosses)
     {
      gWhy = "今日亏损次数到上限";
      return;
     }
   gTradable++;

   // 信号
   bool buy = InpLong && r[0].low <= gLower && r[0].close < gMid && gRSI <= InpRSILow;
   bool sell = InpShort && r[0].high >= gUpper && r[0].close > gMid && gRSI >= InpRSIHigh;
   if(InpEntryMode == 1)
     {
      buy = buy && r[0].close > gLower;
      sell = sell && r[0].close < gUpper;
     }
   if(!buy && !sell)
     {
      gWhy = "没有信号";
      return;
     }
   gSignals++;
   side = buy ? 1 : -1;
   if(buy && sell) // 一根 K 线同时碰到上下轨: 跟 RSI 偏向的那边
      side = gRSI < 50 ? 1 : -1;
   double px = side > 0 ? ask : bid;
   double edge = side * (gMid - px);
   if(edge < InpMinEdgeSpread * gSpread || edge < InpMinTPATR * gATR)
     {
      gWhy = "离中轨太近";
      return;
     }
   double stop = NormalizeDouble(px - side * InpSLATR * gATR, _Digits);
   double target = NormalizeDouble(gMid, _Digits);
   double lots = CalcLots(px, stop);
   if(lots <= 0)
     {
      gWhy = "手数低于最小手数";
      return;
     }
   bool ok = side > 0 ? trade.Buy(lots, _Symbol, 0, stop, target, "meanrev2")
                      : trade.Sell(lots, _Symbol, 0, stop, target, "meanrev2");
   if(!ok)
     {
      PrintFormat("%s 开仓失败: %u %s", _Symbol, trade.ResultRetcode(), trade.ResultRetcodeDescription());
      gWhy = "开仓失败";
      return;
     }
   gOpened++;
   gWhy = "开仓";
   PrintFormat("%s 开%s %.2f 手 @ %s，止损 %s，止盈(中轨) %s，RSI %.1f CHOP %.1f ADX %.1f",
               _Symbol, side > 0 ? "多" : "空", lots, DoubleToString(trade.ResultPrice(), _Digits),
               DoubleToString(stop, _Digits), DoubleToString(target, _Digits), gRSI, gChop, gADX);
}

void ShowStatus()
{
   string s = StringFormat("goldline meanrev v2  %s %s\n", _Symbol, EnumToString(InpTF));
   s += StringFormat("布林 %s / %s / %s  RSI %.1f\n", DoubleToString(gLower, _Digits), DoubleToString(gMid, _Digits),
                     DoubleToString(gUpper, _Digits), gRSI);
   s += StringFormat("CHOP %.1f  ADX %.1f  ATR %s  点差 %s\n", gChop, gADX, DoubleToString(gATR, _Digits), DoubleToString(gSpread, _Digits));
   s += StringFormat("状态: %s   (信号 %d / 开仓 %d)", gWhy, gSignals, gOpened);
   Comment(s);
}

//+------------------------------------------------------------------+
int OnInit()
{
   if(InpBBPeriod < 2 || InpBBDev <= 0 || InpRSIPeriod < 2 || InpATRPeriod < 1 || InpSLATR <= 0 || InpChopPeriod < 2)
     {
      Print("参数不对: 周期至少 2，InpBBDev 和 InpSLATR 要大于 0");
      return INIT_PARAMETERS_INCORRECT;
     }
   hBands = iBands(_Symbol, InpTF, InpBBPeriod, 0, InpBBDev, PRICE_CLOSE);
   hRSI = iRSI(_Symbol, InpTF, InpRSIPeriod, PRICE_CLOSE);
   hATR = iATR(_Symbol, InpTF, InpATRPeriod);
   hADX = iADX(_Symbol, InpHTF, InpADXPeriod);
   if(hBands == INVALID_HANDLE || hRSI == INVALID_HANDLE || hATR == INVALID_HANDLE || hADX == INVALID_HANDLE)
     {
      Print("创建指标失败");
      return INIT_FAILED;
     }
   for(int i = 0; i < 24; i++)
      gSkipHour[i] = false;
   string parts[];
   int n = StringSplit(InpSkipUTCHours, ',', parts);
   for(int i = 0; i < n; i++)
     {
      string p = parts[i];
      StringTrimLeft(p);
      StringTrimRight(p);
      if(p == "")
         continue;
      int h = (int)StringToInteger(p);
      if(h >= 0 && h < 24)
         gSkipHour[h] = true;
     }
   trade.SetExpertMagicNumber(InpMagic);
   trade.SetDeviationInPoints(InpDeviation);
   trade.SetTypeFillingBySymbol(_Symbol);
   return INIT_SUCCEEDED;
}

void OnDeinit(const int reason)
{
   PrintStats();
   IndicatorRelease(hBands);
   IndicatorRelease(hRSI);
   IndicatorRelease(hATR);
   IndicatorRelease(hADX);
   Comment("");
}

void OnTick()
{
   datetime t = iTime(_Symbol, InpTF, 0);
   if(t == 0 || t == gBarTime)
      return;
   gBarTime = t;
   gBars++;
   ComputeBar();
   Stat(gWhy);
   ShowStatus();
}
//+------------------------------------------------------------------+
