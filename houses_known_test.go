package main

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// memoryStorage keeps accounts in memory, for tests that must not touch the real configuration
type memoryStorage struct{ store *AccountStore }

func (m *memoryStorage) SaveCredentials(Credentials) error      { return nil }
func (m *memoryStorage) LoadCredentials() (*Credentials, error) { return nil, nil }
func (m *memoryStorage) DeleteCredentials() error               { return nil }
func (m *memoryStorage) SaveAccounts(store *AccountStore) error { m.store = store; return nil }
func (m *memoryStorage) LoadAccounts() (*AccountStore, error)   { return m.store, nil }

// knownHousesTestSetup gives the test its own database, accounts and tokens
func knownHousesTestSetup(t *testing.T, accounts map[string]*Account) {
	t.Helper()
	dbMutex.Lock()
	oldDB, oldInit := eventDB, dbInitialized
	eventDB, dbInitialized = nil, false
	dbMutex.Unlock()
	oldStorage, oldCreds, oldInstallations := storage, currentCreds, installations
	accountsMutex.Lock()
	oldTokens := accountTokens
	accountTokens = map[string]*AccountToken{}
	accountsMutex.Unlock()
	t.Cleanup(func() {
		dbMutex.Lock()
		if eventDB != nil {
			eventDB.Close()
		}
		eventDB, dbInitialized = oldDB, oldInit
		dbMutex.Unlock()
		storage, currentCreds, installations = oldStorage, oldCreds, oldInstallations
		accountsMutex.Lock()
		accountTokens = oldTokens
		accountsMutex.Unlock()
		forgetWrittenNames()
	})
	if accounts == nil {
		accounts = map[string]*Account{}
	}
	storage = &memoryStorage{store: &AccountStore{Accounts: accounts}}
	currentCreds, installations = nil, map[string]*Installation{}
	forgetWrittenNames()
	if err := InitEventDatabase(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
}

func testInstallation(id, description string) *Installation {
	installation := &Installation{ID: id, Description: description}
	installation.Address.Street = "Weg"
	installation.Address.City = "Ort"
	installation.Gateways = []Gateway{{Serial: "gw" + id, Devices: []GatewayDevice{
		{DeviceID: "0", DeviceType: "heating", ModelID: "E3_Vitocal"},
	}}}
	return installation
}

func TestRememberInstallations(t *testing.T) {
	knownHousesTestSetup(t, nil)

	rememberInstallations("a", map[string]*Installation{"1": testInstallation("1", "Haus"), "2": testInstallation("2", "Laube")})
	rememberInstallations("b", map[string]*Installation{"3": testInstallation("3", "Andere")})
	known := loadKnownInstallations()
	if len(known) != 3 || known["1"].AccountID != "a" || known["3"].AccountID != "b" {
		t.Fatalf("remembered %+v", known)
	}
	house := known["1"].Installation
	if house.Description != "Haus" || len(house.Gateways) != 1 || house.Gateways[0].Devices[0].ModelID != "E3_Vitocal" {
		t.Fatalf("house 1 = %+v", house)
	}
	if house.Address.Street != "" || house.Address.City != "" {
		t.Fatalf("address stored: %+v", house.Address)
	}

	// The account no longer has house 2; the other account keeps its own
	rememberInstallations("a", map[string]*Installation{"1": testInstallation("1", "Haus neu")})
	known = loadKnownInstallations()
	if _, ok := known["2"]; ok || len(known) != 2 || known["1"].Installation.Description != "Haus neu" {
		t.Fatalf("after second login %+v", known)
	}

	forgetInstallations("a")
	known = loadKnownInstallations()
	if len(known) != 1 || known["3"].AccountID != "b" {
		t.Fatalf("after deleting account a %+v", known)
	}
}

func TestRememberDeviceName(t *testing.T) {
	knownHousesTestSetup(t, nil)

	// House not remembered yet: written once it is
	rememberDeviceName("1", "gw1", "0", "Wärmepumpe")
	rememberInstallations("a", map[string]*Installation{"1": testInstallation("1", "Haus")})
	if names := loadKnownInstallations()["1"].Names; len(names) != 0 {
		t.Fatalf("name before the house was known: %v", names)
	}
	rememberDeviceName("1", "gw1", "0", "Wärmepumpe")
	rememberDeviceName("1", "gw1", "1", "Regler")
	if names := loadKnownInstallations()["1"].Names; names["gw1_0"] != "Wärmepumpe" || names["gw1_1"] != "Regler" {
		t.Fatalf("names %v", names)
	}

	// A new login keeps the names, a renamed device gets its new name
	rememberInstallations("a", map[string]*Installation{"1": testInstallation("1", "Haus")})
	rememberDeviceName("1", "gw1", "0", "WP")
	if names := loadKnownInstallations()["1"].Names; names["gw1_0"] != "WP" || names["gw1_1"] != "Regler" {
		t.Fatalf("names after renaming %v", names)
	}
}

func TestAddOfflineInstallations(t *testing.T) {
	tests := []struct {
		name     string
		accounts map[string]*Account
		tokens   map[string]*AccountToken
		live     map[string]*Installation
		want     []string
	}{
		{"active account cannot log in", map[string]*Account{"a": {ID: "a", Active: true}}, nil, nil, []string{"1", "2"}},
		{"account logged in without the house", map[string]*Account{"a": {ID: "a", Active: true}},
			map[string]*AccountToken{"a": {Installations: map[string]*Installation{"1": testInstallation("1", "Haus")}}},
			map[string]*Installation{"1": testInstallation("1", "Live")}, []string{}},
		{"account switched off", map[string]*Account{"a": {ID: "a", Active: false}}, nil, nil, []string{}},
		{"other account only", map[string]*Account{"b": {ID: "b", Active: true}}, nil, nil, []string{}},
		{"no account: copied database", nil, nil, nil, []string{"1", "2"}},
		{"live house stays live", nil, nil, map[string]*Installation{"1": testInstallation("1", "Live")}, []string{"2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			knownHousesTestSetup(t, tt.accounts)
			rememberInstallations("a", map[string]*Installation{"1": testInstallation("1", "Haus"), "2": testInstallation("2", "Laube")})
			rememberDeviceName("2", "gw2", "0", "Laube WP")
			accountsMutex.Lock()
			for id, token := range tt.tokens {
				accountTokens[id] = token
			}
			accountsMutex.Unlock()

			installs := map[string]*Installation{}
			owners := map[string]string{}
			for id, installation := range tt.live {
				installs[id], owners[id] = installation, "live"
			}
			offline := addOfflineInstallations(installs, owners)
			if len(offline) != len(tt.want) {
				t.Fatalf("offline %v, want %v", offline, tt.want)
			}
			for _, id := range tt.want {
				if _, ok := offline[id]; !ok || owners[id] != "a" || installs[id] == nil {
					t.Fatalf("house %s: offline %v owner %q", id, offline, owners[id])
				}
			}
			if _, ok := offline["2"]; ok && offline["2"]["gw2_0"] != "Laube WP" {
				t.Fatalf("names of house 2: %v", offline["2"])
			}
			if tt.live["1"] != nil && installs["1"].Description != "Live" {
				t.Fatalf("live house replaced: %+v", installs["1"])
			}
		})
	}
}

// Without any account (a copied database) the navigation shows the remembered houses, marked offline
func TestStructureOfflineHouses(t *testing.T) {
	knownHousesTestSetup(t, nil)
	rememberInstallations("a", map[string]*Installation{"1": testInstallation("1", "Haus")})
	rememberDeviceName("1", "gw1", "0", "Wärmepumpe")

	recorder := httptest.NewRecorder()
	structureHandler(recorder, httptest.NewRequest("GET", "/api/structure", nil))
	var response StructureResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Houses) != 1 {
		t.Fatalf("houses %+v", response.Houses)
	}
	house := response.Houses[0]
	if !house.Offline || house.Name != "Haus" || house.AccountID != "a" || house.Location != "" {
		t.Fatalf("house %+v", house)
	}
	if len(house.Areas) == 0 || house.Areas[0].Kind != "heating" || house.Areas[0].Devices[0].Name != "Wärmepumpe" {
		t.Fatalf("areas %+v", house.Areas)
	}
}

// Without any account the events of a copied database are still served, not an error
func TestEventsWithoutAccount(t *testing.T) {
	knownHousesTestSetup(t, nil)

	recorder := httptest.NewRecorder()
	eventsHandler(recorder, httptest.NewRequest("GET", "/api/events?days=7", nil))
	if recorder.Code != 500 {
		t.Fatalf("without account and without remembered house: status %d", recorder.Code)
	}

	rememberInstallations("a", map[string]*Installation{"1": testInstallation("1", "Haus")})
	recorder = httptest.NewRecorder()
	eventsHandler(recorder, httptest.NewRequest("GET", "/api/events?days=7", nil))
	if recorder.Code != 200 {
		t.Fatalf("with a remembered house: status %d %s", recorder.Code, recorder.Body.String())
	}
}
