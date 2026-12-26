// Package bus 提供 LISTEN／NOTIFY，以及以 advisory lock 選出負責者（ADR 0042）。
//
// 兩者都使用連線池之外的專用連線，連線字串不能指向 transaction pooling 的 PgBouncer。
package bus
