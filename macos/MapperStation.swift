import SwiftUI
import AppKit
import AVFoundation

private let home = FileManager.default.homeDirectoryForCurrentUser
private let root = home.appendingPathComponent("GP-SDR-runtime/mapper-trial-1214")
private let launcher = home.appendingPathComponent("Desktop/GP-SDR Mapper.command")
private let security = root.appendingPathComponent("security")

struct Radio: Decodable, Identifiable {
    let id, kind, name: String
    let connected: Bool
}
struct Scan: Decodable, Identifiable {
    struct Config: Decodable {
        let deviceID: String
        let scanStrategy: String?
        let timedFT8: Bool?
        let ranges: [Band]?
    }
    struct Band: Decodable {
        let startHz, endHz, stepHz: Double
        var label: String {
            let start = mhz(startHz)
            return startHz == endHz ? start : start + "–" + mhz(endHz)
        }
    }
    struct Progress: Decodable {
        let passesCompleted, checksCompleted: Int
        let hostRevisitSeconds: Double?
        let currentLabel, receiverWarning: String?
        let currentFrequenciesHz: [Double]?
        let streamResets: Int?
        struct Coverage: Decodable { let sampleRateHz: Int? }
        let captureCoverage: Coverage?
    }
    let id, name, state: String
    let config: Config
    let progress: Progress
    let lastError: String?
    var active: Bool { state == "running" || state == "stopping" }
    var mode: String {
        switch config.scanStrategy {
        case "radio": return "Radio Scan"
        case "monitor": return "Band Monitor"
        case "fast": return "Fast discovery"
        case "hold": return "Hold on signal"
        default: return config.timedFT8 == true ? "Timed FT8" : "Identify and record"
        }
    }
}
func mhz(_ hz: Double) -> String {
    String(format: "%.6f", hz / 1e6).replacingOccurrences(of: "\\.?0+$", with: "", options: .regularExpression)
}
struct Signal: Decodable, Identifiable {
    let id: String
    let frequencyHz, strongestDBFS: Double
    let hits, checks: Int
    let name, protocolName, modulation, lastSeen, detectionEvidence, analysisSummary: String?
    let identificationVerified: Bool
    let signalHint: String?
    var label: String {
        for item in [name,protocolName,signalHint,modulation] {
            if let item, !item.isEmpty { return item }
        }
        return "Unknown"
    }
}
struct Results: Decodable {
    let records: [Signal]
    let matched: Int
}
struct StationError: LocalizedError {
    let text: String
    var errorDescription: String? { text }
}
final class LocalOnly: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void) { completionHandler(nil) }
}
@MainActor final class Station: ObservableObject {
    @Published var jobs: [Scan] = []
    @Published var radios: [Radio] = []
    @Published var results = Results(records: [], matched: 0)
    @Published var selected: String?
    @Published var error = ""
    @Published var online = false
    @Published var busy = false
    @Published var search = ""
    private var loading = false
    private let session = URLSession(configuration: .ephemeral, delegate: LocalOnly(), delegateQueue: nil)
    var scan: Scan? { jobs.first { $0.id == selected } }

    func request(_ path: String, query: [URLQueryItem] = [], body: [String:Any]? = nil) async throws -> Data {
        var endpoint = URLComponents(string: "http://127.0.0.1:8076/api/" + path)!
        if !query.isEmpty { endpoint.queryItems = query }
        var req = URLRequest(url: endpoint.url!, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 8)
        let token = try String(contentsOf: security.appendingPathComponent("local-token"), encoding: .utf8)
        req.setValue(token.trimmingCharacters(in: .whitespacesAndNewlines), forHTTPHeaderField: "X-GP-SDR-Local-Token")
        if let body {
            req.httpMethod = "POST"
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONSerialization.data(withJSONObject: body)
        }
        let (data,response) = try await session.data(for: req)
        guard let http = response as? HTTPURLResponse, (200...299).contains(http.statusCode) else {
            let info = try? JSONSerialization.jsonObject(with:data) as? [String:Any]
            throw StationError(text: info?["message"] as? String ?? "Station request failed")
        }
        return data
    }
    func refresh() async {
        guard !loading else { return }
        loading = true
        defer { loading = false }
        do {
            let decoder = JSONDecoder()
            let list = try decoder.decode([Scan]?.self, from: await request("mapper/jobs")) ?? []
            if !online || radios.isEmpty {
                radios = try decoder.decode([Radio].self, from: await request("devices")).filter { $0.connected }
            }
            jobs = list
            if selected == nil || scan == nil { selected = list.first(where: { $0.active })?.id ?? list.first?.id }
            let id = selected
            var params = ["state":"hits","sort":"recent","limit":"150","job":id ?? ""]
            if !search.isEmpty { params["search"] = search }
            let page = try decoder.decode(Results.self, from: await request("mapper/records",query:params.map{ URLQueryItem(name:$0.key,value:$0.value) }))
            if id == selected { results = page }
            online = true
            if !busy && error.hasPrefix("Station unavailable") { error = "" }
        } catch is CancellationError {
        } catch {
            if !Task.isCancelled {
                online = false
                self.error = "Station unavailable · " + String(describing:error)
            }
        }
    }
    func toggle(_ job: Scan) async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        do {
            error = ""
            _ = try await request("mapper/jobs/" + (job.active ? "stop" : "start"),body:["id":job.id])
            await refresh()
        } catch { self.error = error.localizedDescription }
    }
}

struct DeviceSpectrum: Decodable {
    let deviceID: String
    let startFrequencyHz, endFrequencyHz: Double
    let binsDBFS: [Double]
    let capturedAt: String
    var date: Date? {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return formatter.date(from: capturedAt) ?? ISO8601DateFormatter().date(from: capturedAt)
    }
    var fresh: Bool { guard let date else { return false }; return abs(date.timeIntervalSinceNow) < 5 }
}

// URLSession delivers stream fragments on the main queue, where playback and
// selection changes are serialized. A bounded queue prevents stale audio.
final class StationAudio: NSObject, ObservableObject, URLSessionDataDelegate, URLSessionTaskDelegate {
    @Published var status = "Off"
    @Published var volume: Double = 0.7 { didSet { updateVolume() } }
    @Published var muted = false { didSet { updateVolume() } }
    private let engine = AVAudioEngine()
    private var players: [String:AVAudioPlayerNode] = [:]
    private var rates: [String:Int] = [:]
    private var queued: [String:Int] = [:]
    private var allowed: Set<Int64> = []
    private var radioMode = false
    private var session: URLSession?
    private var task: URLSessionDataTask?
    private var pending = Data()
    private var channel = ""
    private var generation = 0
    @Published var gains: [Int64:Double] = [:] { didSet { updateVolume() } }
    @Published var silent: Set<Int64> = [] { didSet { updateVolume() } }
    @Published var solo: Set<Int64> = [] { didSet { updateVolume() } }
    func updateVolume() {
        for (id,player) in players {
            let hz = Int64(id.dropFirst(channel.count)) ?? 0
            let suppressed = !radioMode && (silent.contains(hz) || (!solo.isEmpty && !solo.contains(hz)))
            player.volume = muted || suppressed ? 0 : Float(volume * (gains[hz] ?? 1))
        }
    }
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) { completionHandler(nil) }
    func updateChannels(_ frequencies: [Double]) { allowed = Set(frequencies.map { Int64($0.rounded()) }) }
    func stop() {
        generation += 1; task?.cancel(); task = nil; session?.invalidateAndCancel(); session = nil
        engine.stop(); for player in players.values { player.stop(); engine.detach(player) }; players.removeAll(); rates.removeAll(); queued.removeAll(); pending.removeAll(); channel = ""; status = "Off"
    }
    func start(job: String, radio: Bool, frequencies: [Double]) {
        stop()
        do {
            let token = try String(contentsOf: security.appendingPathComponent("local-token"), encoding: .utf8).trimmingCharacters(in: .whitespacesAndNewlines)
            var request = URLRequest(url: URL(string:"http://127.0.0.1:8076/api/live-audio")!)
            request.timeoutInterval = 3600
            request.setValue(token, forHTTPHeaderField:"X-GP-SDR-Local-Token")
            channel = "station:\(job):"; radioMode = radio; updateChannels(frequencies)
            let config = URLSessionConfiguration.ephemeral
            session = URLSession(configuration: config, delegate:self, delegateQueue:OperationQueue.main)
            task = session?.dataTask(with:request); status = "Connecting"; task?.resume()
        } catch { status = "Audio unavailable: " + error.localizedDescription }
    }
    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive response: URLResponse, completionHandler: @escaping (URLSession.ResponseDisposition) -> Void) {
        guard dataTask === task else { completionHandler(.cancel); return }
        guard let http = response as? HTTPURLResponse, http.statusCode == 200 else { status = "Audio connection failed"; completionHandler(.cancel); return }
        status = "Waiting for audio"; completionHandler(.allow)
    }
    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        guard dataTask === task else { return }
        pending.append(data)
        func word(_ offset: Int, _ count: Int) -> Int {
            var result = 0
            for i in 0..<count { result |= Int(pending[offset+i]) << (8*i) }
            return result
        }
        while pending.count >= 10 {
            let idLength = word(0,2), sampleRate = word(2,4), count = word(6,4)
            guard idLength <= 1024, count <= 1_000_000, sampleRate >= 8000, sampleRate <= 192000 else { stop(); status = "Invalid audio frame"; return }
            let length = 10 + idLength + count*2
            guard pending.count >= length else { break }
            let id = String(data:pending.subdata(in:10..<(10+idLength)), encoding:.utf8)
            if let id, id.hasPrefix(channel), !channel.isEmpty, let hz = Int64(id.dropFirst(channel.count)), id == channel + String(hz), (radioMode || allowed.contains(hz)), count > 0 {
                let id = radioMode ? "follow" : id
                if (queued[id] ?? 0) >= 5 { pending.removeSubrange(0..<length); continue }
                if rates[id] != sampleRate {
                    if let old = players[id] { old.stop(); engine.detach(old) }
                    let player = AVAudioPlayerNode()
                    guard let format = AVAudioFormat(standardFormatWithSampleRate:Double(sampleRate), channels:1) else { stop(); return }
                    engine.attach(player); engine.connect(player,to:engine.mainMixerNode,format:format)
                    player.volume = muted ? 0 : Float(volume)
                    players[id] = player; rates[id] = sampleRate; queued[id] = 0; updateVolume()
                    do { if !engine.isRunning { try engine.start() }; player.play() }
                    catch { stop(); status = "Audio output unavailable"; return }
                }
                if let player = players[id], let format = AVAudioFormat(standardFormatWithSampleRate:Double(sampleRate), channels:1), let buffer = AVAudioPCMBuffer(pcmFormat:format, frameCapacity:AVAudioFrameCount(count)), let samples = buffer.floatChannelData?[0] {
                    buffer.frameLength = AVAudioFrameCount(count)
                    for i in 0..<count { let v = UInt16(pending[10+idLength+i*2]) | (UInt16(pending[11+idLength+i*2]) << 8); samples[i] = Float(Int16(bitPattern:v))/32768 }
                    let current = generation; queued[id,default:0] += 1
                    player.scheduleBuffer(buffer) { DispatchQueue.main.async { if self.generation == current { self.queued[id] = max(0,(self.queued[id] ?? 0)-1) } } }
                    status = "Last audio · " + mhz(Double(hz)) + " MHz"
                }
            }
            pending.removeSubrange(0..<length)
        }
    }
    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        guard task === self.task else { return }
        status = error == nil ? "Audio stream ended" : "Audio disconnected"
    }
}

struct WaterfallPlot: View {
    let snap: DeviceSpectrum
    let history: [[Double]]
    @Binding var selected: Set<Int>
    let stepHz: Double
    func draw(context: inout GraphicsContext, size: CGSize) {
        let height = size.height / CGFloat(max(1,history.count))
        for (row, bins) in history.enumerated() {
            let width = size.width / CGFloat(max(1,bins.count))
            for (index, value) in bins.enumerated() {
                let level = max(0.0,min(1.0,(value + 110)/90))
                let color = Color(hue:0.68-level*0.65,saturation:0.9,brightness:0.15+level*0.85)
                let rect = CGRect(x:CGFloat(index)*width,y:CGFloat(row)*height,width:width+1,height:height+1)
                context.fill(Path(rect),with:.color(color))
            }
        }
        for hz in selected {
            let fraction = (Double(hz)-snap.startFrequencyHz)/(snap.endFrequencyHz-snap.startFrequencyHz)
            let x = CGFloat(fraction)*size.width
            context.fill(Path(CGRect(x:x-1,y:0,width:2,height:size.height)),with:.color(.white))
        }
    }
    func select(x: CGFloat, y: CGFloat, width: CGFloat, height: CGFloat) {
        guard !history.isEmpty, snap.endFrequencyHz > snap.startFrequencyHz, !snap.binsDBFS.isEmpty else { return }
        let fraction = Double(max(0,min(1,x/max(1,width))))
        let index = min(snap.binsDBFS.count-1,Int(fraction*Double(snap.binsDBFS.count)))
        let row = min(history.count-1,max(0,Int(y/max(1,height)*CGFloat(history.count))))
        let bins = history[row]
        let lower = max(0,index-2), upper = min(bins.count-1,index+2)
        guard let peak = (lower...upper).max(by:{bins[$0] < bins[$1]}) else { return }
        let span = snap.endFrequencyHz-snap.startFrequencyHz
        let offset = (Double(peak)+0.5)/Double(snap.binsDBFS.count)*span
        let spacing = stepHz.isFinite && stepHz >= 1 && stepHz <= 1e9 ? stepHz : 1
        let hz = Int((((snap.startFrequencyHz + offset)/spacing).rounded()*spacing).rounded())
        if selected.contains(hz) { selected.remove(hz) } else { selected.insert(hz) }
    }
    var body: some View {
        GeometryReader { geometry in
            Canvas { context, size in draw(context:&context,size:size) }
                .contentShape(Rectangle())
                .gesture(DragGesture(minimumDistance:0).onEnded { value in select(x:value.location.x,y:value.location.y,width:geometry.size.width,height:geometry.size.height) })
        }.frame(height:90)
    }
}

struct NewScan: View {
    @ObservedObject var station: Station
    @Environment(\.dismiss) var dismiss
    @State var name = ""
    @State var bands = ""
    @State var radio = ""
    @State var strategy = "fast"
    @State var decoder = ""
    @State var step = "12.5"
    @State var dwell = "40"
    @State var hold = 15
    @State private var squelch = 0
    @State var message = ""
    @State var saving = false
    @State private var spectrum: DeviceSpectrum?
    @State private var history: [[Double]] = []
    @State private var selectedPeaks: Set<Int> = []
    @State private var frozen = false
    @State private var snapToStep = true
    @State private var spectrumKey = ""
    @State private var lastCapture = ""
    @ViewBuilder var waterfall: some View {
            if strategy == "radio" || strategy == "monitor" {
                HStack {
                    Text("Pick peaks").font(.headline)
                    Toggle("Snap to step",isOn:$snapToStep)
                    Spacer()
                    Button(frozen ? "Resume" : "Freeze") { frozen.toggle() }.disabled(spectrum == nil)
                }
                if let snap = spectrum, (frozen || snap.fresh), !history.isEmpty {
                    WaterfallPlot(snap:snap, history:history, selected:$selectedPeaks, stepHz:snapToStep ? (Double(step) ?? 12.5)*1000 : 1)

                    HStack { Text(mhz(snap.startFrequencyHz)); Spacer(); Text(mhz(snap.endFrequencyHz)+" MHz") }.font(.caption.monospacedDigit())
                } else { Text("Start a scan on this receiver to see its waterfall.").foregroundStyle(.secondary) }
                if !selectedPeaks.isEmpty {
                    Text(selectedPeaks.sorted().map { mhz(Double($0)) }.joined(separator:", ")).font(.caption)
                    Button("Clear picks") { selectedPeaks.removeAll() }
                    Button("Add selected channels") {
                        let lines = selectedPeaks.sorted().map { String(format:"%.6f",Double($0)/1e6) }
                        if !bands.isEmpty && !bands.hasSuffix("\n") { bands += "\n" }
                        bands += lines.joined(separator:"\n"); selectedPeaks.removeAll()
                    }.disabled(selectedPeaks.isEmpty)
                }
            }
    }
    var body: some View {
        ScrollView { VStack(alignment: .leading, spacing: 14) {
            Text("New scan list").font(.title2.bold())
            TextField("List name",text:$name)
            Picker("Receiver",selection:$radio) {
                ForEach(station.radios) { Text($0.name).tag($0.id) }
            }
            Picker("Mode",selection:$strategy) {
                Text("Radio Scan · NFM").tag("radio")
                Text("Band Monitor · NFM").tag("monitor")
                Text("Fast discovery").tag("fast")
                Text("Hold on signal").tag("hold")
                Text("Identify and record").tag("")
            }.onChange(of:strategy) { value in
                if value == "radio" || value == "monitor" { dwell="100" }
                else if value == "" && (Int(dwell) ?? 0)<100 { dwell="250" }
            }
            if strategy.isEmpty {
                Picker("Decoder",selection:$decoder) {
                    Text("Automatic").tag("")
                    Text("P25 Phase 1 · conventional").tag("p25p1")
                    Text("P25 Phase 2 · frame check").tag("p25p2")
                    Text("Digital voice · DSD-FME").tag("dsd-fme")
                    Text("DMR").tag("dmr")
                    Text("APRS · Dire Wolf").tag("direwolf")
                    Text("FT8 · timed HackRF").tag("ft8")
                }.onChange(of:decoder) { _ in dwell="2500" }
                if decoder.hasPrefix("p25") { Text("Channel check only. Trunk following requires a separate session.").font(.caption) }
            }
            if strategy=="hold" || strategy=="radio" { Stepper("Maximum hold · "+String(hold)+" seconds",value:$hold,in:1...300) }
            Text(strategy == "monitor" ? "MHz · one channel per line (1–4)" : "MHz · one range or channel per line").font(.headline)
            if strategy == "radio" {
                Text("Follow one NFM channel until it clears or the timer expires.").foregroundStyle(.secondary)
                HStack {
                    Button("Add 2 m") { bands += (bands.isEmpty ? "" : "\n") + "144-148" }
                    Button("Add 70 cm") { bands += (bands.isEmpty ? "" : "\n") + "420-450" }
                }
            }
            if strategy == "radio" || strategy == "monitor" {
                Picker("Squelch above noise",selection:$squelch) {
                    Text("Automatic").tag(0)
                    ForEach(3...30,id: \.self) { db in Text("\(db) dB").tag(db) }
                }
                Text("Activity is logged. Listen is opt-in and audio is not recorded. Use a free receiver.").font(.caption)
            }
            TextEditor(text:$bands).font(.body.monospaced()).frame(height:90).border(.secondary.opacity(0.4))
            Text("Examples   144-148    420-450    146.52").foregroundStyle(.secondary)
            waterfall

            HStack {
                Text("Step · kHz")
                TextField("12.5", text:$step)
                Text("Dwell · ms")
                TextField("40", text:$dwell)
            }
            if !message.isEmpty { Text(message).foregroundStyle(.orange) }
            HStack {
                Spacer()
                Button("Cancel") { dismiss() }.keyboardShortcut(.cancelAction).disabled(saving)
                Button("Save list") { Task { await save() } }.keyboardShortcut(.defaultAction).disabled(saving)
            }
        }.padding(24) }.frame(width:470, height:720).onAppear { radio=station.radios.first?.id ?? "" }
        .onChange(of:radio) { _ in frozen=false; spectrum=nil; history=[]; selectedPeaks=[]; spectrumKey=""; lastCapture="" }
        .task {
            while !Task.isCancelled {
                do {
                    if frozen || (strategy != "monitor" && strategy != "radio") {
                        try await Task.sleep(nanoseconds:500_000_000)
                        continue
                    }
                    let snapshots = try JSONDecoder().decode([DeviceSpectrum]?.self,from:await station.request("spectra",query:[URLQueryItem(name:"bins",value:"2048")])) ?? []
                    if frozen { continue }
                    if let snap = snapshots.first(where:{$0.deviceID == radio}), snap.fresh, snap.endFrequencyHz > snap.startFrequencyHz, !snap.binsDBFS.isEmpty {
                        let key = "\(snap.deviceID):\(snap.startFrequencyHz):\(snap.endFrequencyHz):\(snap.binsDBFS.count)"
                        if key != spectrumKey { history=[]; spectrumKey=key; lastCapture="" }
                        if snap.capturedAt != lastCapture { history.insert(snap.binsDBFS,at:0); history=Array(history.prefix(40)); lastCapture=snap.capturedAt }
                        spectrum=snap
                    } else { spectrum=nil }
                } catch { spectrum=nil }
                try? await Task.sleep(nanoseconds:1_000_000_000)
            }
        }
    }
    func save() async {
        guard !name.trimmingCharacters(in:.whitespaces).isEmpty, !radio.isEmpty, !bands.isEmpty,
              let spacing=Double(step), spacing>0, spacing.isFinite, let ms=Int(dwell) else {
            message="Enter a list name, receiver, frequencies, step and dwell."; return
        }
        var ranges = [[String:Double]]()
        for line in bands.split(whereSeparator: { $0.isNewline }) {
            let parts = line.replacingOccurrences(of:"–",with:"-").components(separatedBy:"-").map { $0.trimmingCharacters(in:.whitespaces) }
            guard parts.count<=2, let lo=Double(parts.first!), let hi=Double(parts.last!), lo>0, hi>=lo, hi<=100000 else {
                message="Check the range " + String(line); return
            }
            ranges.append(["startHz":lo*1e6,"endHz":hi*1e6,"stepHz":spacing*1000])
        }
        if strategy == "radio" || strategy == "monitor" {
            guard (20...250).contains(ms) else { message="Dwell must be 20–250 ms."; return }
            if strategy == "monitor" && (ranges.isEmpty || ranges.count > 4 || ranges.contains(where: { $0["startHz"] != $0["endHz"] })) {
                message="Band Monitor requires 1–4 individual channels."; return
            }
        }
        let config:[String:Any]=["mode":"discovery","deviceID":radio,"ranges":ranges,"scanStrategy":strategy,
            "dwellMilliseconds":ms,"maxHoldSeconds":hold,"analysisPolicy":"live","capturePolicy":"channel",
            "rejectedIQPolicy":"quarantine","concurrentChannels":strategy.isEmpty ? 128 : 4096]
        var settings=config
        if (strategy=="radio" || strategy=="monitor") && squelch>0 {
            settings["sensitivity"]="manual"
            settings["noiseMarginDB"]=squelch
        }
        if strategy.isEmpty {
            if decoder=="ft8" { settings["timedFT8"]=true }
            else { settings["preferredDecoder"]=decoder }
        }
        let payload:[String:Any]=["name":name,"config":settings]
        saving=true
        defer { saving=false }
        do {
            _ = try await station.request("mapper/plans/preview",body:payload)
            let job = try JSONDecoder().decode(Scan.self,from:await station.request("mapper/jobs",body:payload))
            station.selected=job.id
            await station.refresh()
            dismiss()
        } catch { message=error.localizedDescription }
    }
}

struct P25Session: Decodable {
    struct Health: Decodable {
        let system, state: String
        let losses, recoveries, frequencyChanges: Int
        let lastLockedHz, lastRecoverySeconds: Double?
        let lastDecodedAt: String?
    }
    struct Receiver: Decodable {
        let name, system, state: String
        let streamIndex: Int
        let frequencyHz: Double?
        let talkgroupID, tdmaSlot: Int?
    }
    let engine, state, note: String
    let audioState: String?
    let audioFrames: Int?
    let controlHealth: [Health]?
    let receivers: [Receiver]?
}

struct P25Panel: View {
    let station: Station
    @State private var session: P25Session?
    @State private var unavailable = false

    var body: some View {
        ScrollView {
            VStack(alignment:.leading,spacing:10) {
                Text("P25 trunking session").font(.headline)
                if unavailable {
                    Text("Session status unavailable").foregroundStyle(.orange)
                } else if let s = session {
                    Text(s.engine + " · " + s.state).bold()
                    Text(s.note).foregroundStyle(.secondary)
                    if s.state == "running" {
                        Text("Audio · " + (s.audioState ?? "unknown") + " · " + String(s.audioFrames ?? 0) + " frames")
                    }
                    ForEach(s.controlHealth ?? [], id: \.system) { h in
                        Divider()
                        Text(h.system + " · " + h.state).bold()
                        Text("Losses \(h.losses) · Recoveries \(h.recoveries) · Channel changes \(h.frequencyChanges)")
                        if let hz=h.lastLockedHz { Text("Last lock · " + mhz(hz) + " MHz") }
                        if let at=h.lastDecodedAt { Text("Last decoded · " + at) }
                        if let seconds=h.lastRecoverySeconds { Text(String(format:"Last recovery · %.1f s",seconds)) }
                    }
                    ForEach(s.receivers ?? [], id: \.streamIndex) { rx in
                        Divider()
                        Text(rx.name + " · " + rx.system).bold()
                        Text(rx.state.replacingOccurrences(of:"_",with:" "))
                        if let hz=rx.frequencyHz { Text(mhz(hz)+" MHz") }
                        if let tg=rx.talkgroupID { Text("Talkgroup \(tg)") }
                        if let slot=rx.tdmaSlot { Text("TDMA slot \(slot+1)") }
                    }
                } else { ProgressView() }
            }.frame(maxWidth:.infinity,alignment:.leading).padding()
        }.frame(width:400,height:310)
        .task {
            while !Task.isCancelled {
                do {
                    let data = try await station.request("p25/status")
                    session = try JSONDecoder().decode(P25Session.self,from:data)
                    unavailable = false
                } catch { unavailable = true }
                try? await Task.sleep(nanoseconds:2_500_000_000)
            }
        }
    }
}

struct MapperView: View {
    @StateObject private var station = Station()
    @State private var create = false
    @State private var showP25 = false
    @State private var chosen: String?
    @State private var confirmStop = false
    @StateObject private var audio = StationAudio()
    @State private var audioEnabled = false

    var sidebar: some View {
        ScrollView { LazyVStack(alignment:.leading,spacing:6) {
            ForEach([true,false],id:\.self) { active in
                Text(active ? "Scanning" : "Saved lists").font(.headline).foregroundStyle(.secondary).padding(.top,10)
                Group {
                    ForEach(station.jobs.filter { $0.active==active }) { job in
                        Button { station.selected=job.id } label: {
                        HStack {
                            Image(systemName: active ? "waveform" : "list.bullet")
                                .foregroundStyle(active ? Color.green : Color.secondary)
                            VStack(alignment:.leading,spacing:3) {
                                Text(job.name).lineLimit(2)
                                Text(job.mode).font(.caption).foregroundStyle(.secondary)
                            }
                        }.frame(maxWidth:.infinity,alignment:.leading).padding(8)
                        .background(station.selected==job.id ? Color.accentColor.opacity(0.16) : Color.clear,in:RoundedRectangle(cornerRadius:7))
                        .contentShape(Rectangle())
                        }.buttonStyle(.plain)
                    }
                }
            }
        }.padding(.horizontal,12) }.navigationSplitViewColumnWidth(min:220,ideal:260,max:400)
    }
    func summary(_ scan: Scan) -> some View {
        let p=scan.progress
        return VStack(alignment:.leading,spacing:10) {
            HStack {
                Text(scan.name).font(.title2.bold())
                Spacer()
                Button {
                    if scan.active { confirmStop = true }
                    else { Task { await station.toggle(scan) } }
                } label: {
                    Label(scan.active ? "Stop" : "Start",systemImage:scan.active ? "stop.fill":"play.fill")
                }.buttonStyle(.borderedProminent).tint(scan.active ? .red : .accentColor)
                .disabled(!station.online || station.busy || scan.state=="stopping")
                .confirmationDialog("Stop this receiver’s current scan?",isPresented:$confirmStop) {
                    Button("Stop scan",role:.destructive) { Task { await station.toggle(scan) } }
                }
            }
            Text((scan.config.ranges ?? []).map(\.label).joined(separator:", ")+" MHz")
                .lineLimit(2).foregroundStyle(.secondary)
            HStack(spacing:16) {
                Label(p.passesCompleted.formatted()+" passes",systemImage:"repeat")
                Text(p.checksCompleted.formatted()+" checks")
                if let seconds=p.hostRevisitSeconds { Text(String(format:"%.2f s revisit",seconds)) }
                if let rate=p.captureCoverage?.sampleRateHz,rate>0 { Text(mhz(Double(rate))+" MS/s") }
            }.monospacedDigit()
            if scan.active, let label=p.currentLabel { Text(label).foregroundStyle(.secondary) }
            if scan.active && (scan.config.scanStrategy == "radio" || scan.config.scanStrategy == "monitor") {
                HStack {
                    Toggle("Listen",isOn:$audioEnabled).toggleStyle(.switch)
                    Toggle("Mute",isOn:$audio.muted)
                    Slider(value:$audio.volume,in:0...1).frame(width:100)
                    Text(audio.status).font(.caption).foregroundStyle(.secondary)
                }
            }
            if audioEnabled && scan.active && scan.config.scanStrategy == "monitor" {
                ForEach((scan.config.ranges ?? []).map { Int64($0.startHz.rounded()) },id: \.self) { hz in
                    HStack {
                        Text(mhz(Double(hz))+" MHz").monospacedDigit().frame(width:135,alignment:.leading)
                        Slider(value:Binding(get:{ audio.gains[hz] ?? 1 },set:{ audio.gains[hz]=$0 }),in:0...1).frame(maxWidth:180)
                        Button(audio.silent.contains(hz) ? "Unmute" : "Mute") {
                            if !audio.silent.insert(hz).inserted { audio.silent.remove(hz) }
                        }
                        Button(audio.solo.contains(hz) ? "Unsolo" : "Solo") {
                            if !audio.solo.insert(hz).inserted { audio.solo.remove(hz) }
                        }
                    }
                }
            }
            if let warning=p.receiverWarning { Text(warning).foregroundStyle(.orange) }
            if let resets=p.streamResets, resets>0 { Text("Receiver stream resets: \(resets)").foregroundStyle(.secondary) }
            if let error=scan.lastError,!error.isEmpty { Text(error).foregroundStyle(.orange) }
        }.padding(18)
    }
    func updateAudio() {
        guard audioEnabled, let scan=station.scan, scan.active,
              (scan.config.scanStrategy == "radio" || scan.config.scanStrategy == "monitor") else { audio.stop(); return }
        audio.start(job:scan.id,radio:scan.config.scanStrategy == "radio",frequencies:(scan.config.ranges ?? []).map { $0.startHz })
    }
    var body: some View {
        NavigationSplitView { sidebar } detail: {
            VStack(alignment:.leading,spacing:0) {
                if !station.error.isEmpty { Text(station.error).foregroundStyle(.orange).padding() }
                if !station.online {
                    Button("Open station launcher") { NSWorkspace.shared.open(launcher) }.padding()
                }
                if let scan=station.scan {
                    summary(scan)
                    Divider()
                    HStack {
                        Text("Signal log").font(.headline)
                        Text("\(station.results.records.count) of \(station.results.matched)").foregroundStyle(.secondary)
                        Spacer()
                        TextField("Filter signals",text:$station.search).frame(maxWidth:200)
                    }.padding(.horizontal,18).padding(.vertical,12)
                    Table(station.results.records, selection:$chosen) {
                        TableColumn("MHz") { Text(mhz($0.frequencyHz)).monospacedDigit() }.width(min:80,ideal:90)
                        TableColumn("Signal") { item in
                            HStack {
                                if item.identificationVerified { Image(systemName:"checkmark.seal.fill").foregroundStyle(.green) }
                                Text(item.label)
                            }
                        }
                        TableColumn("Hits / checks") { Text("\($0.hits) / \($0.checks)").monospacedDigit() }
                        TableColumn("Peak") { Text(String(format:"%.1f dBFS",$0.strongestDBFS)) }
                    }
                    if let item=station.results.records.first(where:{$0.id==chosen}) {
                        VStack(alignment:.leading,spacing:4) {
                            Text(mhz(item.frequencyHz)+" MHz · "+(item.identificationVerified ? "Verified" : "Unconfirmed")).bold()
                            Text(item.detectionEvidence ?? item.analysisSummary ?? item.signalHint ?? "No decoder evidence yet.")
                            if let last=item.lastSeen { Text("Last heard · "+last).foregroundStyle(.secondary) }
                        }.textSelection(.enabled).padding(14)
                    }
                } else { Text("Choose a scan list or create a new one.").padding() }
                Spacer(minLength:0)
            }
        }.frame(minWidth:900,minHeight:540)
        .toolbar {
            ToolbarItemGroup {
                Label(station.online ? "Connected" : "Connecting",systemImage:"circle.fill")
                    .foregroundStyle(station.online ? Color.green : Color.secondary)
                Button("P25") { showP25.toggle() }
                    .help("P25 session and control channel status")
                    .popover(isPresented:$showP25) { P25Panel(station:station) }
                Button { create=true } label: { Label("New list",systemImage:"plus") }
                    .disabled(!station.online).keyboardShortcut("n")
                Button { NSWorkspace.shared.open(security.appendingPathComponent("bootstrap.html")) }
                    label: { Label("Open browser",systemImage:"safari") }.help("Open the web interface")
            }
        }
        .sheet(isPresented:$create) { NewScan(station:station) }
        .onChange(of:audioEnabled) { _ in updateAudio() }
        .onChange(of:station.jobs.map { "\($0.id):\($0.state)" }) { _ in
            if let scan=station.scan, scan.active { audio.updateChannels((scan.config.ranges ?? []).map { $0.startHz }) }
            else { audioEnabled=false; audio.stop() }
        }
        .onChange(of:station.selected) { _ in
            audioEnabled=false; audio.stop(); audio.gains=[:]; audio.silent=[]; audio.solo=[]
            station.results=Results(records:[],matched:0)
            chosen=nil
            Task { await station.refresh() }
        }
        .task {
            while !Task.isCancelled {
                await station.refresh()
                if CommandLine.arguments.contains("--check") {
                    try? await Task.sleep(nanoseconds:300_000_000)
                    print("Station check",station.online,station.jobs.count,station.results.matched,station.error)
                    exit(station.online && !station.jobs.isEmpty ? 0 : 1)
                }
                try? await Task.sleep(nanoseconds:2_000_000_000)
            }
        }
    }
}

@main struct MapperStationApp: App {
    var body: some Scene {
        Window("GP-SDR Mapper",id:"mapper") { MapperView() }
            .defaultSize(width:1120,height:720)
    }
}
