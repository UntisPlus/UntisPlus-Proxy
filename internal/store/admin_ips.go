package store

import "untis-proxy/internal/access"

const adminIPAllowlistSetting = "admin-ip-allowlist"

func (s *Store) AdminIPAllowlist() (access.IPAllowlist, error) {
	raw, found, err := s.GetSetting(adminIPAllowlistSetting)
	if err != nil {
		return access.IPAllowlist{}, err
	}
	if !found {
		raw = "all"
	}
	return access.ParseIPAllowlist(raw)
}

func (s *Store) SetAdminIPAllowlist(raw string) (access.IPAllowlist, error) {
	list, err := access.ParseIPAllowlist(raw)
	if err != nil {
		return list, err
	}
	return list, s.SetSetting(adminIPAllowlistSetting, list.String())
}
