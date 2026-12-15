/**
 * vc-history.js
 * History page of a house (/verlauf): the values scripts record for it with record() and setExternalRoom(),
 * drawn by the history of the heating page (dashboard-temperature-chart.js), here without a device.
 * Houses without a heating device have no heating page, so the small curves of their values lead here.
 */

// The history of the heating page reads these; without gateway and device it shows only recorded values
let currentInstallationId = '';
let currentGatewaySerial = '';
let currentDeviceId = '';

// The history shows or hides its section; it hides it while the data recording is off
function setDashboardSection(id, visible) {
    const section = document.getElementById(id);
    if (section) section.hidden = !visible;
    if (id === 'verlauf' && !visible) {
        showHistoryNote('Die Datenaufzeichnung ist aus',
            'Messwerte und Räume aus Skripten werden nur aufgehoben, solange die Datenaufzeichnung läuft.',
            { href: '/accounts', text: 'Datenaufzeichnung einrichten' });
    }
}

function showHistoryNote(title, text, link) {
    const box = document.getElementById('historyNote');
    box.textContent = '';
    const empty = document.createElement('div');
    empty.className = 'vc-empty';
    const heading = document.createElement('strong');
    heading.textContent = title;
    const body = document.createElement('p');
    body.textContent = text;
    empty.append(heading, body);
    if (link) {
        const a = document.createElement('a');
        a.className = 'vc-btn';
        a.href = link.href;
        a.textContent = link.text;
        empty.append(a);
    }
    const card = document.createElement('div');
    card.className = 'vc-card';
    card.append(empty);
    box.append(card);
}

(async () => {
    try {
        await window.ViCockpit.ready;
    } catch (err) {
        // Without the structure there is no house to show
    }
    const house = window.ViCockpit.house();
    if (!house) {
        showHistoryNote('Noch keine Anlage', 'Lege ein Konto oder ein Haus ohne Viessmann an.', { href: '/accounts', text: 'Konto einrichten' });
        return;
    }
    currentInstallationId = house.installationId;
    const name = house.name || house.location || 'Installation ' + house.installationId;
    document.getElementById('currentInstallation').textContent = name;
    document.title = 'Verlauf ' + name + ' - ViCockpit';
    initTemperatureChart();
})();
