//+------------------------------------------------------------------+
//| GoldlineSwingPullback.mq5  (结构回抽)                             |
//| M5 定结构趋势，M1 等回抽到前方摆动点的高位/低位、动能变弱时出信号 |
//| 只打印信号和在图上画标记，不下单                                  |
//+------------------------------------------------------------------+
//
// 1. 找摆动点 (InpStructTF，默认 M5，只用已收盘的 K 线):
//    ZigZag 按幅度: 价格从最近的极值反向走了 InpZZATR 倍 ATR(14) 以上，
//    这个极值就确认为摆动高点 (H) 或摆动低点 (L)。高低点一定交替出现，
//    确认之后不会再变。启动时用最近 InpHistoryBars 根 K 线回放一遍。
//
// 2. 结构趋势 (最近 3 个摆动高点和 3 个摆动低点，越往后越新):
//    下跌: H1 > H2 > H3 且 L1 > L2 > L3 (每一个至少低 InpTolATR 倍 ATR)
//    上涨: 反过来
//    当前价涨破最近的摆动高点 → 下跌结构被破坏 (跌破最近的摆动低点同理)。
//
// 3. 做空信号 (InpEntryTF，默认 M1，每根 K 线收盘时判断):
//    a. 结构是下跌，且没被破坏；
//    b. 价格到了前方摆动高点下方的高位区:
//         区间顶 = 最近的摆动高点 H
//         区间底 = 当前这段下跌的最低点 + InpZoneFrac × (H − 这个最低点)
//       这根 M1 的最高价进入了 [区间底, 区间顶]；
//    c. 向上的动能变弱: 最近 InpPeakLookback 根里 RSI(14) 到过 InpRSIPeak 以上，
//       这根的 RSI 比上一根低，并且 (InpRequireCandle) 这根收阴。
//    参考止损 = H + InpSLBufATR × ATR，参考目标 = 这段下跌的最低点。
//    做多完全对称 (上涨结构里回抽到前方摆动低点上方的低位区)。
//    InpOnePerLeg: 每段 (两个摆动点之间) 同一方向只出一次信号。
//
// 4. 虚拟统计: 每个信号按参考止损和目标往后跟踪 (只看 M1 的最高价/最低价，
//    同一根同时碰到止损和目标时按止损算)，测试结束时打印胜率和平均 R。
//    这只用来判断结构和信号准不准，没算点差和滑点。
//
// 图上: 摆动点标 H / L 并用线连起来，信号画箭头。左上角显示当前结构和区间。

#property copyright "goldline"
#property version   "1.00"
#property description "结构回抽: M5 摆动结构 + M1 动能减弱 (只出信号，不下单)"

input group "周期"
input ENUM_TIMEFRAMES InpStructTF    = PERIOD_M5; // 结构周期
input ENUM_TIMEFRAMES InpEntryTF     = PERIOD_M1; // 入场周期
input int             InpHistoryBars = 1000;      // 启动时回放多少根结构周期 K 线

input group "摆动点 (结构周期)"
input int    InpATRPeriod = 14;
input double InpZZATR     = 2.0;  // 反向走多少倍 ATR 才确认摆动点 (越大点越少)
input double InpTolATR    = 0.2;  // "更低 / 更高" 至少差多少倍 ATR

input group "入场 (入场周期)"
input bool   InpShort         = true;  // 下跌结构里逢高做空
input bool   InpLong          = true;  // 上涨结构里逢低做多
input double InpZoneFrac      = 0.5;   // 回抽到这段走势的多少比例以上才算高位 (0.5 = 一半)
input int    InpRSIPeriod     = 14;
input double InpRSIPeak       = 60;    // 做空: 最近几根 RSI 到过它以上
input double InpRSITrough     = 40;    // 做多: 最近几根 RSI 到过它以下
input int    InpPeakLookback  = 5;     // 在最近几根 K 线里找 RSI 的高点 / 低点
input bool   InpRequireCandle = true;  // 还要求这根收阴 (做空) / 收阳 (做多)
input double InpSLBufATR      = 0.3;   // 参考止损在摆动点外多少倍 ATR (结构周期)
input bool   InpOnePerLeg     = true;  // 每段走势同一方向只出一次信号

input group "显示"
input bool   InpDraw  = true;   // 在图上画摆动点和信号
input bool   InpAlert = false;  // 出信号时弹窗提醒 (实时图表)

struct Swing
  {
   datetime          t;
   double            p;
  };

struct VSignal
  {
   int               side;
   datetime          t;
   double            entry, sl, tp;
   bool              open;
  };

int      hATR = INVALID_HANDLE, hRSI = INVALID_HANDLE;
bool     gReady = false;   // 历史回放完成
bool     gReplaying = false;
datetime gStructBar = 0, gEntryBar = 0;

Swing    gHighs[], gLows[];
int      gZZDir = 0;       // 0 = 还没确认第一个点，1 = 在向上走 (找高点)，-1 = 在向下走 (找低点)
double   gExt = 0, gHiExt = 0, gLoExt = 0;
datetime gExtT = 0, gHiT = 0, gLoT = 0;
datetime gLastSwingT = 0;
double   gLastSwingP = 0;
int      gLegId = 0, gShortLeg = -1, gLongLeg = -1;

int      gTrend = 0;       // 1 上涨，-1 下跌，0 不明
string   gTrendDesc = "";
double   gATRs = 0;        // 结构周期 ATR
double   gZoneTop = 0, gZoneBot = 0;
int      gZoneSide = 0;

VSignal  gSigs[];
int      gSignals = 0, gWins = 0, gLosses = 0;
double   gSumR = 0;

//+------------------------------------------------------------------+
//| 工具                                                              |
//+------------------------------------------------------------------+
string Px(double p) { return DoubleToString(p, _Digits); }
string Tm(datetime t) { return TimeToString(t, TIME_DATE | TIME_MINUTES); }

void Push(Swing &arr[], datetime t, double p)
{
   int n = ArraySize(arr);
   if(n >= 10)
     {
      for(int i = 1; i < n; i++)
         arr[i - 1] = arr[i];
      n--;
     }
   ArrayResize(arr, n + 1);
   arr[n].t = t;
   arr[n].p = p;
}

void DrawText(string name, datetime t, double p, string text, color c, ENUM_ANCHOR_POINT anchor)
{
   if(!InpDraw)
      return;
   ObjectCreate(0, name, OBJ_TEXT, 0, t, p);
   ObjectSetString(0, name, OBJPROP_TEXT, text);
   ObjectSetInteger(0, name, OBJPROP_COLOR, c);
   ObjectSetInteger(0, name, OBJPROP_FONTSIZE, 8);
   ObjectSetInteger(0, name, OBJPROP_ANCHOR, anchor);
   ObjectSetInteger(0, name, OBJPROP_SELECTABLE, false);
}

void DrawLine(string name, datetime t1, double p1, datetime t2, double p2, color c)
{
   if(!InpDraw)
      return;
   ObjectCreate(0, name, OBJ_TREND, 0, t1, p1, t2, p2);
   ObjectSetInteger(0, name, OBJPROP_COLOR, c);
   ObjectSetInteger(0, name, OBJPROP_RAY_RIGHT, false);
   ObjectSetInteger(0, name, OBJPROP_SELECTABLE, false);
}

void DrawArrow(string name, ENUM_OBJECT type, datetime t, double p, color c)
{
   if(!InpDraw)
      return;
   ObjectCreate(0, name, type, 0, t, p);
   ObjectSetInteger(0, name, OBJPROP_COLOR, c);
   ObjectSetInteger(0, name, OBJPROP_WIDTH, 2);
   ObjectSetInteger(0, name, OBJPROP_SELECTABLE, false);
}

//+------------------------------------------------------------------+
//| 摆动点 (ZigZag 按 ATR 幅度)                                       |
//+------------------------------------------------------------------+
void AddSwing(bool high, datetime t, double p, datetime confirmed)
{
   if(high)
      Push(gHighs, t, p);
   else
      Push(gLows, t, p);
   gLegId++;
   string id = IntegerToString((long)t) + (high ? "H" : "L");
   if(gLastSwingT > 0)
      DrawLine("GSP_line_" + id, gLastSwingT, gLastSwingP, t, p, clrSilver);
   DrawText("GSP_" + id, t, p, (high ? "H " : "L ") + Px(p), high ? clrTomato : clrDodgerBlue,
            high ? ANCHOR_LOWER : ANCHOR_UPPER);
   gLastSwingT = t;
   gLastSwingP = p;
   if(!gReplaying)
      PrintFormat("%s 摆动%s点确认: %s @ %s (确认于 %s 收盘)", EnumToString(InpStructTF), high ? "高" : "低",
                  Px(p), Tm(t), Tm(confirmed));
}

// 一根已收盘的结构周期 K 线
void ZZUpdate(const MqlRates &r, double atr)
{
   double thr = InpZZATR * atr;
   datetime done = r.time + PeriodSeconds(InpStructTF);
   if(gZZDir == 0)
     {
      if(gHiT == 0 || r.high > gHiExt)
        {
         gHiExt = r.high;
         gHiT = r.time;
        }
      if(gLoT == 0 || r.low < gLoExt)
        {
         gLoExt = r.low;
         gLoT = r.time;
        }
      if(gHiT < r.time && gHiExt - r.low >= thr)
        {
         AddSwing(true, gHiT, gHiExt, done);
         gZZDir = -1;
         gExt = r.low;
         gExtT = r.time;
        }
      else
         if(gLoT < r.time && r.high - gLoExt >= thr)
           {
            AddSwing(false, gLoT, gLoExt, done);
            gZZDir = 1;
            gExt = r.high;
            gExtT = r.time;
           }
      return;
     }
   if(gZZDir < 0)
     {
      if(r.low < gExt)
        {
         gExt = r.low;
         gExtT = r.time;
        }
      else
         if(r.high - gExt >= thr)
           {
            AddSwing(false, gExtT, gExt, done);
            gZZDir = 1;
            gExt = r.high;
            gExtT = r.time;
           }
     }
   else
     {
      if(r.high > gExt)
        {
         gExt = r.high;
         gExtT = r.time;
        }
      else
         if(gExt - r.low >= thr)
           {
            AddSwing(true, gExtT, gExt, done);
            gZZDir = -1;
            gExt = r.low;
            gExtT = r.time;
           }
     }
}

//+------------------------------------------------------------------+
//| 结构趋势                                                          |
//+------------------------------------------------------------------+
void UpdateTrend(double price)
{
   int nh = ArraySize(gHighs), nl = ArraySize(gLows);
   int trend = 0;
   string desc = "摆动点不够";
   if(nh >= 3 && nl >= 3)
     {
      double tol = InpTolATR * gATRs;
      double h1 = gHighs[nh - 3].p, h2 = gHighs[nh - 2].p, h3 = gHighs[nh - 1].p;
      double l1 = gLows[nl - 3].p, l2 = gLows[nl - 2].p, l3 = gLows[nl - 1].p;
      string hs = StringFormat("H %s → %s → %s", Px(h1), Px(h2), Px(h3));
      string ls = StringFormat("L %s → %s → %s", Px(l1), Px(l2), Px(l3));
      bool down = h2 < h1 - tol && h3 < h2 - tol && l2 < l1 - tol && l3 < l2 - tol;
      bool up = h2 > h1 + tol && h3 > h2 + tol && l2 > l1 + tol && l3 > l2 + tol;
      if(down && price > h3)
         desc = StringFormat("下跌结构被破坏: 价格 %s 涨破最近高点 %s | %s | %s", Px(price), Px(h3), hs, ls);
      else
         if(up && price < l3)
            desc = StringFormat("上涨结构被破坏: 价格 %s 跌破最近低点 %s | %s | %s", Px(price), Px(l3), hs, ls);
         else
            if(down)
              {
               trend = -1;
               desc = "下跌 | " + hs + " | " + ls;
              }
            else
               if(up)
                 {
                  trend = 1;
                  desc = "上涨 | " + hs + " | " + ls;
                 }
               else
                  desc = "不明 | " + hs + " | " + ls;
     }
   if(trend != gTrend && !gReplaying && gReady)
      PrintFormat("%s 结构: %s", EnumToString(InpStructTF), desc);
   gTrend = trend;
   gTrendDesc = desc;

   // 回抽区间
   gZoneSide = 0;
   gZoneTop = gZoneBot = 0;
   if(trend < 0)
     {
      double h = gHighs[nh - 1].p;
      double low = gZZDir > 0 ? gLows[nl - 1].p : gExt; // 这段下跌的最低点
      if(gZZDir < 0 && gLows[nl - 1].p < low)
         low = gLows[nl - 1].p;
      if(h > low)
        {
         gZoneSide = -1;
         gZoneTop = h;
         gZoneBot = low + InpZoneFrac * (h - low);
        }
     }
   else
      if(trend > 0)
        {
         double l = gLows[nl - 1].p;
         double high = gZZDir < 0 ? gHighs[nh - 1].p : gExt; // 这段上涨的最高点
         if(gZZDir > 0 && gHighs[nh - 1].p > high)
            high = gHighs[nh - 1].p;
         if(high > l)
           {
            gZoneSide = 1;
            gZoneBot = l;
            gZoneTop = high - InpZoneFrac * (high - l);
           }
        }
}

// 启动时回放历史
bool Replay()
{
   MqlRates r[];
   double atr[];
   ArraySetAsSeries(r, false);
   ArraySetAsSeries(atr, false);
   int n = CopyRates(_Symbol, InpStructTF, 1, InpHistoryBars, r);
   if(n <= InpATRPeriod + 2 || CopyBuffer(hATR, 0, 1, n, atr) != n)
      return false;
   gReplaying = true;
   for(int i = 0; i < n; i++)
      if(atr[i] != EMPTY_VALUE && atr[i] > 0)
        {
         gATRs = atr[i];
         ZZUpdate(r[i], atr[i]);
        }
   gReplaying = false;
   gStructBar = iTime(_Symbol, InpStructTF, 0);
   UpdateTrend(SymbolInfoDouble(_Symbol, SYMBOL_BID));
   PrintFormat("回放 %d 根 %s K 线: 摆动高点 %d 个、低点 %d 个。当前结构: %s",
               n, EnumToString(InpStructTF), ArraySize(gHighs), ArraySize(gLows), gTrendDesc);
   return true;
}

//+------------------------------------------------------------------+
//| 入场周期                                                          |
//+------------------------------------------------------------------+
// 虚拟跟踪已出的信号
void TrackSignals(const MqlRates &e)
{
   for(int i = 0; i < ArraySize(gSigs); i++)
     {
      if(!gSigs[i].open || e.time <= gSigs[i].t)
         continue;
      int s = gSigs[i].side;
      bool hitSL = s < 0 ? e.high >= gSigs[i].sl : e.low <= gSigs[i].sl;
      bool hitTP = s < 0 ? e.low <= gSigs[i].tp : e.high >= gSigs[i].tp;
      if(!hitSL && !hitTP)
         continue;
      gSigs[i].open = false;
      double risk = MathAbs(gSigs[i].sl - gSigs[i].entry);
      if(hitSL)
        {
         gLosses++;
         gSumR -= 1;
         PrintFormat("[虚拟] %s 信号 (%s) 打到止损 %s", s < 0 ? "做空" : "做多", Tm(gSigs[i].t), Px(gSigs[i].sl));
        }
      else
        {
         double rr = risk > 0 ? MathAbs(gSigs[i].tp - gSigs[i].entry) / risk : 0;
         gWins++;
         gSumR += rr;
         PrintFormat("[虚拟] %s 信号 (%s) 到达目标 %s，+%.2fR", s < 0 ? "做空" : "做多", Tm(gSigs[i].t), Px(gSigs[i].tp), rr);
        }
     }
}

void Signal(int side, const MqlRates &e, double rsi)
{
   double entry = side < 0 ? SymbolInfoDouble(_Symbol, SYMBOL_BID) : SymbolInfoDouble(_Symbol, SYMBOL_ASK);
   double sl, tp;
   if(side < 0)
     {
      sl = gZoneTop + InpSLBufATR * gATRs;
      tp = gZZDir > 0 ? gLows[ArraySize(gLows) - 1].p : MathMin(gExt, gLows[ArraySize(gLows) - 1].p);
     }
   else
     {
      sl = gZoneBot - InpSLBufATR * gATRs;
      tp = gZZDir < 0 ? gHighs[ArraySize(gHighs) - 1].p : MathMax(gExt, gHighs[ArraySize(gHighs) - 1].p);
     }
   double risk = side * (entry - sl), reward = side * (tp - entry);
   if(risk <= 0 || reward <= 0)
      return; // 价格已越过止损或目标
   gSignals++;
   if(side < 0)
      gShortLeg = gLegId;
   else
      gLongLeg = gLegId;
   int n = ArraySize(gSigs);
   ArrayResize(gSigs, n + 1);
   gSigs[n].side = side;
   gSigs[n].t = e.time;
   gSigs[n].entry = entry;
   gSigs[n].sl = sl;
   gSigs[n].tp = tp;
   gSigs[n].open = true;
   string msg = StringFormat("[信号] %s %s @ %s | 区间 %s ~ %s | RSI %.1f | 参考止损 %s 目标 %s (盈亏比 %.2f) | %s",
                             side < 0 ? "逢高做空" : "逢低做多", _Symbol, Px(entry), Px(gZoneBot), Px(gZoneTop), rsi,
                             Px(sl), Px(tp), reward / risk, gTrendDesc);
   Print(msg);
   if(InpAlert && !MQLInfoInteger(MQL_TESTER))
      Alert(msg);
   DrawArrow("GSP_sig_" + IntegerToString((long)e.time), side < 0 ? OBJ_ARROW_SELL : OBJ_ARROW_BUY,
             e.time, side < 0 ? e.high : e.low, side < 0 ? clrRed : clrLime);
}

void OnEntryBar()
{
   MqlRates e[];
   ArraySetAsSeries(e, true);
   if(CopyRates(_Symbol, InpEntryTF, 1, 1, e) != 1)
      return;
   TrackSignals(e[0]);
   if(gZoneSide == 0)
      return;
   int k = MathMax(2, InpPeakLookback);
   double rsi[];
   ArraySetAsSeries(rsi, true);
   if(CopyBuffer(hRSI, 0, 1, k, rsi) != k)
      return;
   double peak = rsi[ArrayMaximum(rsi)], trough = rsi[ArrayMinimum(rsi)];
   if(gZoneSide < 0 && InpShort && (!InpOnePerLeg || gShortLeg != gLegId))
     {
      bool inZone = e[0].high >= gZoneBot && e[0].high <= gZoneTop;
      bool weak = peak >= InpRSIPeak && rsi[0] < rsi[1] && (!InpRequireCandle || e[0].close < e[0].open);
      if(inZone && weak)
         Signal(-1, e[0], rsi[0]);
     }
   if(gZoneSide > 0 && InpLong && (!InpOnePerLeg || gLongLeg != gLegId))
     {
      bool inZone = e[0].low <= gZoneTop && e[0].low >= gZoneBot;
      bool weak = trough <= InpRSITrough && rsi[0] > rsi[1] && (!InpRequireCandle || e[0].close > e[0].open);
      if(inZone && weak)
         Signal(1, e[0], rsi[0]);
     }
}

void ShowStatus()
{
   string s = StringFormat("结构回抽 (只出信号)  %s  结构 %s / 入场 %s\n", _Symbol, EnumToString(InpStructTF), EnumToString(InpEntryTF));
   s += "结构: " + gTrendDesc + "\n";
   if(gZoneSide < 0)
      s += StringFormat("逢高做空区间: %s ~ %s\n", Px(gZoneBot), Px(gZoneTop));
   else
      if(gZoneSide > 0)
         s += StringFormat("逢低做多区间: %s ~ %s\n", Px(gZoneBot), Px(gZoneTop));
      else
         s += "没有回抽区间\n";
   s += StringFormat("信号 %d (虚拟: 目标 %d / 止损 %d)", gSignals, gWins, gLosses);
   Comment(s);
}

//+------------------------------------------------------------------+
int OnInit()
{
   if(InpATRPeriod < 1 || InpZZATR <= 0 || InpRSIPeriod < 2 || InpZoneFrac < 0 || InpZoneFrac >= 1 || InpHistoryBars < 50)
     {
      Print("参数不对: InpZZATR 要大于 0，InpZoneFrac 在 0 到 1 之间，InpHistoryBars 至少 50");
      return INIT_PARAMETERS_INCORRECT;
     }
   if(PeriodSeconds(InpEntryTF) > PeriodSeconds(InpStructTF))
      Print("提示: 入场周期比结构周期还大");
   hATR = iATR(_Symbol, InpStructTF, InpATRPeriod);
   hRSI = iRSI(_Symbol, InpEntryTF, InpRSIPeriod, PRICE_CLOSE);
   if(hATR == INVALID_HANDLE || hRSI == INVALID_HANDLE)
     {
      Print("创建指标失败");
      return INIT_FAILED;
     }
   return INIT_SUCCEEDED;
}

void OnDeinit(const int reason)
{
   if(gSignals > 0)
     {
      int open = gSignals - gWins - gLosses;
      int closed = gWins + gLosses;
      PrintFormat("== 结构回抽统计: 信号 %d 个，到目标 %d、打止损 %d、未结束 %d；胜率 %.1f%%，平均 %.2fR / 笔 (未计点差)",
                  gSignals, gWins, gLosses, open, closed > 0 ? 100.0 * gWins / closed : 0, closed > 0 ? gSumR / closed : 0);
     }
   IndicatorRelease(hATR);
   IndicatorRelease(hRSI);
   Comment("");
   if(!MQLInfoInteger(MQL_TESTER))
      ObjectsDeleteAll(0, "GSP_");
}

void OnTick()
{
   if(!gReady)
     {
      if(!Replay())
         return;
      gReady = true;
      gEntryBar = iTime(_Symbol, InpEntryTF, 0);
      ShowStatus();
      return;
     }
   // 先处理结构周期 (M5 收盘和 M1 收盘在同一时刻时，结构先更新)
   datetime ts = iTime(_Symbol, InpStructTF, 0);
   if(ts != 0 && ts != gStructBar)
     {
      gStructBar = ts;
      MqlRates r[];
      ArraySetAsSeries(r, true);
      double a = 0;
      double atr[];
      if(CopyRates(_Symbol, InpStructTF, 1, 1, r) == 1 && CopyBuffer(hATR, 0, 1, 1, atr) == 1 && atr[0] != EMPTY_VALUE && atr[0] > 0)
        {
         a = atr[0];
         gATRs = a;
         ZZUpdate(r[0], a);
        }
     }
   double bid = SymbolInfoDouble(_Symbol, SYMBOL_BID);
   datetime te = iTime(_Symbol, InpEntryTF, 0);
   if(te != 0 && te != gEntryBar)
     {
      gEntryBar = te;
      UpdateTrend(bid);
      OnEntryBar();
      ShowStatus();
     }
}
//+------------------------------------------------------------------+
