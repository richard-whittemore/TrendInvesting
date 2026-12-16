// Package floatingpointaudit contains no production code. It exists for its
// tests, which hold the module's Go files, production and test, to the
// floating-point determinism rule of ADR 0017 and docs/development.md: no
// product that the compiler may fuse into a multiply-add unless it is rounded
// by an explicit conversion.
package floatingpointaudit
