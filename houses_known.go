package main

import (
	"encoding/json"
	"log"
	"sync"
	"time"
)

// Houses as last seen at Viessmann. ViCockpit learns the houses and devices of an account at its login;
// without a connection it would know no house at all, and history and consumption could not show what the
// database holds. So every login remembers them in the database, and a house is taken from there while
// its account cannot log in. A database copied to a computer without any account shows them the same way,
// as an archive. The address is not stored: a database gets copied and passed on.

// knownInstallation is a house as remembered at the last login of its account
type knownInstallation struct {
	AccountID    string
	Installation *Installation
	Names        map[string]string // device names (device.name) by knownDeviceKey
}

func knownDeviceKey(gatewaySerial, deviceID string) string {
	return gatewaySerial + "_" + deviceID
}

// knownHousesTable opens the database if it exists and makes sure the table is there
func knownHousesTable() bool {
	if !scriptTablesIfDatabase() {
		return false
	}
	_, err := eventDB.Exec(`
	CREATE TABLE IF NOT EXISTS known_installations (
		installation_id TEXT PRIMARY KEY,
		account_id TEXT NOT NULL,
		installation TEXT NOT NULL,       -- Installation as JSON, without the address
		names TEXT NOT NULL DEFAULT '{}', -- device names by "gatewaySerial_deviceId"
		updated_at TEXT NOT NULL
	)`)
	return err == nil
}

// rememberInstallations stores the houses an account reported at its login and forgets the ones it no longer has
func rememberInstallations(accountID string, installations map[string]*Installation) {
	if accountID == "" || !knownHousesTable() {
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for id, installation := range installations {
		if installation == nil {
			continue
		}
		stored := *installation
		stored.Address = Installation{}.Address
		data, err := json.Marshal(&stored)
		if err != nil {
			continue
		}
		if _, err := eventDB.Exec(`INSERT INTO known_installations (installation_id, account_id, installation, updated_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(installation_id) DO UPDATE SET account_id = excluded.account_id,
				installation = excluded.installation, updated_at = excluded.updated_at`,
			id, accountID, string(data), now); err != nil {
			log.Printf("Remembering house %s: %v", id, err)
		}
	}

	rows, err := eventDB.Query(`SELECT installation_id FROM known_installations WHERE account_id = ?`, accountID)
	if err != nil {
		return
	}
	var gone []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && installations[id] == nil {
			gone = append(gone, id)
		}
	}
	rows.Close()
	for _, id := range gone {
		eventDB.Exec(`DELETE FROM known_installations WHERE installation_id = ? AND account_id = ?`, id, accountID)
	}
	if len(gone) > 0 {
		forgetWrittenNames()
	}
}

// forgetInstallations removes the remembered houses of a deleted account
func forgetInstallations(accountID string) {
	if !knownHousesTable() {
		return
	}
	eventDB.Exec(`DELETE FROM known_installations WHERE account_id = ?`, accountID)
	forgetWrittenNames()
}

// knownNameWritten holds the device names already in the table, so a page load writes only what changed
var (
	knownNameMutex   sync.Mutex
	knownNameWritten = map[string]string{}
)

// forgetWrittenNames is called when houses left the table: if one comes back, its names are written again
func forgetWrittenNames() {
	knownNameMutex.Lock()
	knownNameWritten = map[string]string{}
	knownNameMutex.Unlock()
}

// rememberDeviceName stores the name of a device of a remembered house
func rememberDeviceName(installationID, gatewaySerial, deviceID, name string) {
	if name == "" {
		return
	}
	key := installationID + ":" + knownDeviceKey(gatewaySerial, deviceID)
	knownNameMutex.Lock()
	defer knownNameMutex.Unlock()
	if knownNameWritten[key] == name || !knownHousesTable() {
		return
	}
	var data string
	if err := eventDB.QueryRow(`SELECT names FROM known_installations WHERE installation_id = ?`, installationID).Scan(&data); err != nil {
		return // House not remembered yet: next time
	}
	names := map[string]string{}
	json.Unmarshal([]byte(data), &names)
	if names[knownDeviceKey(gatewaySerial, deviceID)] != name {
		names[knownDeviceKey(gatewaySerial, deviceID)] = name
		encoded, _ := json.Marshal(names)
		if _, err := eventDB.Exec(`UPDATE known_installations SET names = ? WHERE installation_id = ?`, string(encoded), installationID); err != nil {
			return
		}
	}
	knownNameWritten[key] = name
}

// loadKnownInstallations returns the remembered houses by installation ID
func loadKnownInstallations() map[string]knownInstallation {
	known := map[string]knownInstallation{}
	if !knownHousesTable() {
		return known
	}
	rows, err := eventDB.Query(`SELECT installation_id, account_id, installation, names FROM known_installations`)
	if err != nil {
		return known
	}
	defer rows.Close()
	for rows.Next() {
		var id, accountID, data, names string
		if rows.Scan(&id, &accountID, &data, &names) != nil {
			continue
		}
		var installation Installation
		if json.Unmarshal([]byte(data), &installation) != nil {
			continue
		}
		k := knownInstallation{AccountID: accountID, Installation: &installation, Names: map[string]string{}}
		json.Unmarshal([]byte(names), &k.Names)
		known[id] = k
	}
	return known
}

// addOfflineInstallations adds the remembered houses whose account cannot log in now, or all of them
// when no account is set up (a copied database). A house of an account that is switched off or did
// log in without it stays away. Returns the device names of the added houses by installation ID.
func addOfflineInstallations(installations map[string]*Installation, owners map[string]string) map[string]map[string]string {
	offline := map[string]map[string]string{}
	known := loadKnownInstallations()
	if len(known) == 0 {
		return offline
	}
	store, err := LoadAccounts()
	if err != nil || store == nil {
		return offline
	}
	noAccount := len(store.Accounts) == 0 && currentCreds == nil

	loggedIn := map[string]bool{}
	accountsMutex.RLock()
	for accountID, token := range accountTokens {
		if token != nil && len(token.Installations) > 0 {
			loggedIn[accountID] = true
		}
	}
	accountsMutex.RUnlock()

	for id, k := range known {
		if installations[id] != nil || loggedIn[k.AccountID] {
			continue
		}
		account := store.Accounts[k.AccountID]
		if !noAccount && (account == nil || !account.Active) {
			continue
		}
		installations[id] = k.Installation
		owners[id] = k.AccountID
		offline[id] = k.Names
	}
	return offline
}
