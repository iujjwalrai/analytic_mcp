package connections

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func validConfig() DatabaseConfig {
	return DatabaseConfig{
		Name: "shop", Host: "db.example.com", Port: 5432,
		Database: "shop", Username: "reader", Password: "pw", SSLMode: SSLRequire,
	}
}

func TestNormalizeDefaults(t *testing.T) {
	c := DatabaseConfig{Name: "  shop ", Host: " db.example.com "}.Normalize()
	if c.Name != "shop" || c.Host != "db.example.com" {
		t.Errorf("whitespace not trimmed: %+v", c)
	}
	if c.Port != 5432 {
		t.Errorf("Port = %d, want 5432", c.Port)
	}
	if c.SSLMode != SSLRequire {
		t.Errorf("SSLMode = %q, want require", c.SSLMode)
	}
}

func TestValidate(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	cases := map[string]struct {
		mutate func(*DatabaseConfig)
		field  string
	}{
		"empty name":           {func(c *DatabaseConfig) { c.Name = "" }, "name"},
		"long name":            {func(c *DatabaseConfig) { c.Name = strings.Repeat("a", 101) }, "name"},
		"empty host":           {func(c *DatabaseConfig) { c.Host = "" }, "host"},
		"unix socket host":     {func(c *DatabaseConfig) { c.Host = "/var/run/postgresql" }, "host"},
		"host with params":     {func(c *DatabaseConfig) { c.Host = "db?sslmode=disable" }, "host"},
		"host with userinfo":   {func(c *DatabaseConfig) { c.Host = "evil@db" }, "host"},
		"host with list":       {func(c *DatabaseConfig) { c.Host = "a,b" }, "host"},
		"port zero":            {func(c *DatabaseConfig) { c.Port = 0 }, "port"},
		"port too big":         {func(c *DatabaseConfig) { c.Port = 70000 }, "port"},
		"empty database":       {func(c *DatabaseConfig) { c.Database = "" }, "database"},
		"empty username":       {func(c *DatabaseConfig) { c.Username = "" }, "username"},
		"empty password":       {func(c *DatabaseConfig) { c.Password = "" }, "password"},
		"huge password":        {func(c *DatabaseConfig) { c.Password = strings.Repeat("p", 1025) }, "password"},
		"unsupported ssl mode": {func(c *DatabaseConfig) { c.SSLMode = "prefer" }, "ssl_mode"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := validConfig()
			tc.mutate(&c)
			var ve *ValidationError
			if err := c.Validate(); !errors.As(err, &ve) || ve.Field != tc.field {
				t.Fatalf("Validate() = %v, want ValidationError on %s", err, tc.field)
			}
		})
	}
}

func TestDatabaseConfigNeverPrintsPassword(t *testing.T) {
	c := validConfig()
	c.Password = "hunter2-very-secret"
	for _, out := range []string{fmt.Sprint(c), fmt.Sprintf("%+v", c), fmt.Sprintf("%v", &c)} {
		if strings.Contains(out, c.Password) {
			t.Errorf("formatted config leaks password: %s", out)
		}
	}
}
