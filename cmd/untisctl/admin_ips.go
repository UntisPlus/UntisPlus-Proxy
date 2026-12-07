package main

import (
	"fmt"
	"os"
	"strings"

	"untis-proxy/internal/access"
	"untis-proxy/internal/store"
)

func cmdAdminIPs(st *store.Store, args []string) {
	if len(args) == 1 && args[0] == "show" {
		if raw := strings.TrimSpace(os.Getenv("UNTIS_ADMIN_ALLOWED_IPS")); raw != "" {
			configured, err := access.ParseIPAllowlist(raw)
			if err != nil {
				fatal("UNTIS_ADMIN_ALLOWED_IPS: %v", err)
			}
			fmt.Printf("Container environment override: %s\n", configured)
		}
		stored, err := st.AdminIPAllowlist()
		if err != nil {
			fatal("read admin allowlist: %v", err)
		}
		fmt.Printf("Database policy: %s\n", stored)
		return
	}
	if len(args) >= 2 && args[0] == "set" {
		list, err := st.SetAdminIPAllowlist(strings.Join(args[1:], " "))
		if err != nil {
			fatal("set admin allowlist: %v", err)
		}
		fmt.Printf("Saved admin IP allowlist: %s\n", list)
		if strings.TrimSpace(os.Getenv("UNTIS_ADMIN_ALLOWED_IPS")) != "" {
			fmt.Println("The configured container environment still overrides the saved policy.")
		}
		return
	}
	fatal("use admin-ips show or admin-ips set IP_OR_RANGE... (or set all)")
}
