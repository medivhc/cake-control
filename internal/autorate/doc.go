// Package autorate 实现“数据面测量、控制面决策”的 RTT/CAKE 双信号控制律。
//
// 本包只依赖 policy 与 clock，输入 Sample、输出 Decision，不直接调用
// 数据面；因此可单测、可回放。见 docs/DESIGN.md §7。
package autorate
