// Package logging writes xserial application events and raw local output.
//
// Device traffic does not belong here and remains on stdout. Diagnostics use
// Warnf and Errorf and follow the GNU form "xserial: warning: message" with
// no timestamp or fields; prompts, help, and in-place progress use Logger.Raw
// without formatting. TextFormatter writes logfmt for records tools parse,
// such as the MCP audit stream.
package logging
