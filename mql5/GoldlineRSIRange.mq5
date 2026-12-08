//+------------------------------------------------------------------+
//| GoldlineRSIRange.mq5                                             |
//| 1 小时 ADX < 20 判断为震荡，1 分钟 RSI 超买做空、超卖做多         |
//+------------------------------------------------------------------+
//
// 规则 (每根 InpTF (默认 M1) K 线收盘时判断，下一根开盘市价进):
//   震荡: InpHTF (默认 H1) 上已收盘那根的 ADX(14) < InpADXMax (20)。
//   做空: RSI(14) > InpRSISell (65)。
//   做多: RSI(14) < InpRSIBuy (35)。
//   InpCrossOnly = true 时只在 RSI 刚越过阈值的那根做 (信号少，不会在同一段超买里
//   连续进场)；false 时只要还在超买 / 超卖区、又没有持仓就进。
//
// 离场 (都可以关掉):
//   RSI 回到 InpExitRSI (50): 空单 RSI <= 50、多单 RSI >= 50 时收盘市价平仓；
//   止损: 开仓价外 InpSLATR 倍 ATR (挂在持仓上)；
//   止盈: 开仓价外 InpTPATR 倍 ATR (默认 0 = 不设，靠 RSI 回到 50 离场)；
//   时间止损: 持有 InpMaxHoldBars 根 K 线；
//   震荡结束: 大周期 ADX > InpExitADX (25) 时平仓。
//
// 同一时间最多一个持仓。测试结束时日志里会打印统计 (每根 K 线收盘时的状态)。
// 手数按 InpRiskMoney / 止损距离算，名义价值最多 InpMaxNotional (假设账户货币 = 报价货币)。

#property copyright "goldline"
#property version   "1.00"
#property description "H1 ADX 震荡 + M1 RSI 反向"

#include <Trade/Trade.mqh>

input group "周期"
input ENUM_TIMEFRAMES InpTF  = PERIOD_M1; // 交易周期 (RSI)
input ENUM_TIMEFRAMES InpHTF = PERIOD_H1; // 判断震荡的周期 (ADX)

input group "信号"
input int    InpRSIPeriod = 14;
input double InpRSISell   = 65;    // RSI 高于它做空
input double InpRSIBuy    = 35;    // RSI 低于它做多
input bool   InpCrossOnly = false; // true = 只在 RSI 刚越过阈值的那根 K 线做
input int    InpADXPeriod = 14;
input double InpADXMax    = 20;    // 大周期 ADX 低于它才算震荡
input bool   InpLong      = true;
input bool   InpShort     = true;

input group "离场"
input double InpExitRSI     = 50;   // RSI 回到这里平仓，0 = 不用
input int    InpATRPeriod   = 14;
input double InpSLATR       = 2.0;  // 止损 = 开仓价外几倍 ATR，0 = 不设止损 (不建议)
input double InpTPATR       = 0;    // 止盈 = 开仓价外几倍 ATR，0 = 不设
input int    InpMaxHoldBars = 60;   // 持有几根 K 线后平仓，0 = 不限
input double InpExitADX     = 25;   // 大周期 ADX 超过它平仓，0 = 不用

input group "仓位"
input double InpRiskMoney   = 20;    // 每单打到止损大约亏多少 (账户货币)，0 = 按最大名义价值开
input double InpMaxNotional = 10000; // 单笔最大名义价值 (账户货币)
input double InpFixedLots   = 0;     // > 0 时固定手数，忽略上面两项

input group "其它"
input double InpMaxSpreadATR = 0;        // 点差超过 ATR 的这个倍数不开仓，0 = 不检查
input long   InpMagic        = 20261210;
input int    InpDeviation    = 30;       // 市价单允许的滑点 (点)

CTrade   trade;
int      hRSI = INVALID_HANDLE, hATR = INVALID_HANDLE, hADX = INVALID_HANDLE;
datetime gBarTime = 0;

string gWhy = "";
double gRSI = 0, gPrevRSI = 0, gATR = 0, gADX = -1, gSpread = 0;

string gStatKeys[];
int    gStatCounts[];
int    gBars = 0, gRange = 0, gSignals = 0, gOpened = 0;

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
   PrintFormat("== 统计 (%s %s): 收盘 %d 根 K 线，震荡 (ADX < %g) %d 根 (%.1f%%)，出现信号 %d 次，开仓 %d 次",
               _Symbol, EnumToString(InpTF), gBars, InpADXMax, gRange, 100.0 * gRange / gBars, gSignals, gOpened);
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

double Buf(int handle, int buffer, int shift)
{
   double v[];
   if(CopyBuffer(handle, buffer, shift, 1, v) != 1)
      return EMPTY_VALUE;
   return v[0];
}

bool GetPosition(ulong &ticket, int &side, datetime &opened)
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
      opened = (datetime)PositionGetInteger(POSITION_TIME);
      return true;
     }
   return false;
}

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
void ComputeBar()
{
   gRSI = Buf(hRSI, 0, 1);
   gPrevRSI = Buf(hRSI, 0, 2);
   gATR = Buf(hATR, 0, 1);
   double a = Buf(hADX, 0, 1); // 大周期上已收盘的那根
   gADX = a == EMPTY_VALUE ? -1 : a;
   if(gRSI == EMPTY_VALUE || gPrevRSI == EMPTY_VALUE || gATR == EMPTY_VALUE || gATR <= 0 || gADX < 0)
     {
      gWhy = "指标还没准备好";
      return;
     }
   double ask = SymbolInfoDouble(_Symbol, SYMBOL_ASK), bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   gSpread = ask - bid;
   bool isRange = gADX < InpADXMax;
   if(isRange)
      gRange++;

   // 有持仓: 检查离场
   ulong ticket;
   int side;
   datetime opened;
   if(GetPosition(ticket, side, opened))
     {
      int held = iBarShift(_Symbol, InpTF, opened, false);
      string why = "";
      if(InpExitRSI > 0 && ((side < 0 && gRSI <= InpExitRSI) || (side > 0 && gRSI >= InpExitRSI)))
         why = StringFormat("RSI 回到 %.1f", gRSI);
      else
         if(InpMaxHoldBars > 0 && held >= InpMaxHoldBars)
            why = StringFormat("时间止损: 持有 %d 根 K 线", held);
         else
            if(InpExitADX > 0 && gADX > InpExitADX)
               why = StringFormat("震荡结束: 大周期 ADX %.1f > %g", gADX, InpExitADX);
      if(why != "")
         ClosePos(ticket, why);
      gWhy = "有持仓";
      return;
     }

   if(!isRange)
     {
      gWhy = "不是震荡 (大周期 ADX)";
      return;
     }
   if(InpMaxSpreadATR > 0 && gSpread > InpMaxSpreadATR * gATR)
     {
      gWhy = "点差太大";
      return;
     }
   bool sell = InpShort && gRSI > InpRSISell && (!InpCrossOnly || gPrevRSI <= InpRSISell);
   bool buy = InpLong && gRSI < InpRSIBuy && (!InpCrossOnly || gPrevRSI >= InpRSIBuy);
   if(!buy && !sell)
     {
      gWhy = "RSI 没到阈值";
      return;
     }
   gSignals++;
   side = buy ? 1 : -1;
   double px = side > 0 ? ask : bid;
   double sl = InpSLATR > 0 ? NormalizeDouble(px - side * InpSLATR * gATR, _Digits) : 0;
   double tp = InpTPATR > 0 ? NormalizeDouble(px + side * InpTPATR * gATR, _Digits) : 0;
   double lots = CalcLots(px, sl > 0 ? sl : px - side * 2 * gATR);
   if(lots <= 0)
     {
      gWhy = "手数低于最小手数";
      return;
     }
   bool ok = side > 0 ? trade.Buy(lots, _Symbol, 0, sl, tp, "rsirange")
                      : trade.Sell(lots, _Symbol, 0, sl, tp, "rsirange");
   if(!ok)
     {
      PrintFormat("%s 开仓失败: %u %s", _Symbol, trade.ResultRetcode(), trade.ResultRetcodeDescription());
      gWhy = "开仓失败";
      return;
     }
   gOpened++;
   gWhy = "开仓";
   PrintFormat("%s 开%s %.2f 手 @ %s，RSI %.1f，大周期 ADX %.1f，止损 %s，止盈 %s",
               _Symbol, side > 0 ? "多" : "空", lots, DoubleToString(trade.ResultPrice(), _Digits), gRSI, gADX,
               sl > 0 ? DoubleToString(sl, _Digits) : "-", tp > 0 ? DoubleToString(tp, _Digits) : "-");
}

void ShowStatus()
{
   string s = StringFormat("goldline RSI 震荡  %s %s\n", _Symbol, EnumToString(InpTF));
   s += StringFormat("RSI %.1f  (做空 > %g，做多 < %g)\n", gRSI, InpRSISell, InpRSIBuy);
   s += StringFormat("%s ADX %.1f  (震荡 < %g)  ATR %s\n", EnumToString(InpHTF), gADX, InpADXMax, DoubleToString(gATR, _Digits));
   s += StringFormat("状态: %s   (信号 %d / 开仓 %d)", gWhy, gSignals, gOpened);
   Comment(s);
}

//+------------------------------------------------------------------+
int OnInit()
{
   if(InpRSIPeriod < 2 || InpADXPeriod < 2 || InpATRPeriod < 1 || InpRSIBuy >= InpRSISell)
     {
      Print("参数不对: 周期至少 2，InpRSIBuy 要小于 InpRSISell");
      return INIT_PARAMETERS_INCORRECT;
     }
   hRSI = iRSI(_Symbol, InpTF, InpRSIPeriod, PRICE_CLOSE);
   hATR = iATR(_Symbol, InpTF, InpATRPeriod);
   hADX = iADX(_Symbol, InpHTF, InpADXPeriod);
   if(hRSI == INVALID_HANDLE || hATR == INVALID_HANDLE || hADX == INVALID_HANDLE)
     {
      Print("创建指标失败");
      return INIT_FAILED;
     }
   trade.SetExpertMagicNumber(InpMagic);
   trade.SetDeviationInPoints(InpDeviation);
   trade.SetTypeFillingBySymbol(_Symbol);
   return INIT_SUCCEEDED;
}

void OnDeinit(const int reason)
{
   PrintStats();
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
