"""Import the printed vocabulary indexes of the four English Vocabulary in Use editions.

Usage: python3 scripts/import_vocabulary.py /path/to/books  (requires pdfplumber)
Only short lexical entries and their unit references are kept, never the exercise
texts, keys, pronunciations or example sentences. Page numbers below are 1-based
PDF positions, not the printed page labels.
"""
import argparse
from collections import defaultdict
import json
from pathlib import Path
import re
import unicodedata

ROOT = Path(__file__).resolve().parents[1]
BOOKS = [
    ("elementary", "Elementary 3rd", 160, 170, 60),
    ("intermediate", "Pre-Intermediate&Intermediate 4th", 247, 262, 100),
    ("upper", "Upper-Intermediate 4th", 259, 279, 101),
    ("advanced", "Advanced 3rd", 279, 300, 101),
]


def index_rows(book, page, chars):
    # Each edition uses three columns. The headword and unit references use
    # the regular text face, whereas IPA is set in a separate phonetic font.
    cuts = [(280, 503), (301, 494), (301, 494), (210, 371)][book]
    if page == 161 and book == 0:
        cuts = (265, 495)
    columns = [[], [], []]
    for left, right, top, size, char, face in chars:
        if face != "SourceSansPro-Regular":
            continue
        if page == BOOKS[book][2] and top < [130, 160, 160, 90][book]:
            continue
        column = int(left >= cuts[0]) + int(left >= cuts[1])
        columns[column].append((top, left, right, char, size))

    for column in columns:
        lines = []
        for char in sorted(column):
            if not lines or char[0] - lines[-1][0][0] > 3:
                lines.append([])
            lines[-1].append(char)
        for line in lines:
            text, end = "", None
            for _, left, right, char, size in sorted(line, key=lambda item: item[1]):
                # Word spaces are sometimes encoded by moving the pen.
                if end is not None and left - end > size * 0.16:
                    text += " "
                text += char
                end = right
            yield " ".join(text.split())


def entries(rows):
    pending = ""
    for line in rows:
        pending = (pending + " " + line).strip()
        if pending.endswith(",") and re.search(r"\d,$", pending):
            continue
        if not re.search(r"\d$", pending):
            continue
        match = re.fullmatch(r"(.+?)(\d[\d, ]*)", pending)
        if match:
            word, refs = match.groups()
            units = [int(n) for n in refs.replace(" ", "").split(",") if n]
            if word.strip() == "town hall" and units == [2929]:
                units = [29]
            if word.startswith("watch 4,"):
                yield "watch", [4, 23, 24]
                word = "watch television"
            if word.startswith("reasonable 19,"):
                word, units = "reasonable", [19, 22]
            if word.strip() == "export n export v":
                word = "export"
            yield word.strip(), units
        pending = ""


def clean(word):
    word = unicodedata.normalize("NFKC", word).translate(str.maketrans({
        "\ue01e": "ff", "\ue01d": "ft", "’": "'", "‘": "'", "–": "-",
    }))
    # Missing glyphs in the PDF text layer, misprints, and a sample slot
    # whose optional words would otherwise leave an incomplete headword.
    word = {
        "ook": "e-book", "ard": "e-card", "sportsprogramme": "sports programme",
        "cange out of": "change out of", "have a (swim/drink, etc.)": "have a swim",
    }.get(word, word)
    word = re.sub(r"\s*(?:\[[^]]*\]|\([^)]*\))", "", word).strip()
    word = re.sub(r"\s+(?:n|v|adj|adv|prep|conj|pron|phr v)(?:, (?:n|v|adj|adv))*\.?$", "", word)
    word = word.strip(" /").replace("BluetoothTM", "Bluetooth")
    if not re.fullmatch(r"[A-Za-zÀ-ž0-9]+(?:[' -][A-Za-zÀ-ž0-9]+)*", word):
        return None
    if not 3 <= len(word) <= 40 or len(word.split()) > 5 or not word[0].isalpha():
        return None
    if re.search(r"\b(sb|sth|smb|etc)\b", word) or word.lower() in STOP:
        return None
    if word in {"I wish you would wouldn't", "sing someone's something's praises",
                "household word name", "life in the fast line", "put somebody something in the shade"}:
        return None
    return word


STOP = set("""the and for that there these those this them with from into are was were
had have has may should would could how when what your their our you which whose only
him her his she they who whom why any all can but some isn't it's such more much
many will just too very itself its then not than yes another one two three""".split())


def read_index(path, book, start, end):
    import pdfplumber
    with pdfplumber.open(path) as pdf:
        for number in range(start, end + 1):
            page = pdf.pages[number - 1]
            chars = ((round(c["x0"], 2), round(c["x1"], 2), round(c["top"], 2),
                      round(c["size"], 2), c["text"], c["fontname"].split("+")[-1])
                     for c in page.chars)
            yield from index_rows(book, number, chars)
            page.close()

# One selectable level. Numbers refer to teaching units, not PDF pages.
# Columns follow BOOKS. General word building / grammar units are kept
# separately from scenes so a suffix or study tip cannot become a situation.
SCENES = [
    ("home", "居家与日常", "Home & routines", "🏡",
     [[11, 12, 13, 36, 47], [16, 17, 18], [11, 12], [18]]),
    ("relationships", "人物与关系", "People & relationships", "🤝",
     [[1, 2, 5, 7], [10, 11, 12, 13, 14, 15], [7, 8, 9, 10, 43, 44, 49], [8, 9, 10, 11, 12, 13, 14, 15, 19]]),
    ("food", "饮食与餐厅", "Food & dining", "🍽️",
     [[10, 22], [24, 25, 49], [22], [23, 24]]),
    ("shopping", "购物与消费", "Shopping & money", "🛍️",
     [[4, 19, 20], [19, 21, 22, 23], [27, 40], [17, 34, 46, 49]]),
    ("travel", "旅行与交通", "Travel & transport", "🧳",
     [[18, 21, 29, 32], [26, 28, 29, 30, 46, 47, 48, 50, 51], [25, 31, 32, 99], [25, 26, 27, 35]]),
    ("school", "校园与学习", "School & study", "📚",
     [[15], [1, 2, 3, 4, 31, 32, 33, 34, 97], [4, 14, 15], [1, 2, 79, 80, 81]]),
    ("work", "职场与商务", "Work & business", "💼",
     [[14], [35, 36, 37, 38, 39, 40, 96, 98], [16, 17, 60], [3, 4, 5, 6, 7, 55]]),
    ("leisure", "运动与休闲", "Sports & leisure", "🎨",
     [[23, 24, 25, 26], [41, 42, 43, 44, 45], [18, 19, 20, 21], [16, 20, 21, 22]]),
    ("health", "身体与健康", "Health & fitness", "🩺",
     [[3, 6], [9, 20], [28, 29, 30, 46, 47], [51, 52, 53, 54]]),
    ("digital", "科技与媒体", "Technology & media", "💻",
     [[16, 17, 35], [52, 53, 54, 55], [33, 34, 35, 36, 37], [47, 48, 50, 56, 57, 100]]),
    ("nature", "自然与环境", "Nature & environment", "🌿",
     [[28, 30, 31, 37], [6, 7, 8, 27, 58], [6, 23, 24, 26], [28, 29, 32, 33, 58]]),
    ("society", "社会与文化", "Society & culture", "🏛️",
     [[27, 33, 34], [5, 56, 57, 59], [5, 13, 38, 39], [36, 37, 38, 39, 40, 41, 42, 43, 44, 45, 89, 99, 101]]),
    ("conversation", "对话与情感", "Conversation & feelings", "💬",
     [[8, 9, 48], [65, 66, 67, 68, 69, 76, 95, 99], [42, 45, 48, 50, 67, 69, 95, 96], [62, 69, 70, 72, 73, 74, 75, 76, 77, 78, 82, 83, 84, 94, 97]]),
]


def classify(reader):
    groups = []
    for i, (name, _, start, end, count) in enumerate(BOOKS):
        scenes = {}
        for key, _, _, _, units in SCENES:
            for unit in units[i]:
                if unit in scenes:
                    raise ValueError(f"{name} {unit} belongs to multiple scenes")
                scenes[unit] = key
        by_unit = defaultdict(dict)
        for headword, refs in entries(reader(i, start, end)):
            term = clean(headword)
            if term:
                for unit in refs:
                    if not 1 <= unit <= count:
                        raise ValueError(f"Bad unit for {headword!r}: {unit}")
                    by_unit[unit].setdefault(term.casefold(), term)
        # Study unit 4 has no index entries. These are taken from its
        # explanation of context clues on the teaching page (printed p.14).
        if name == "upper":
            for term in ["context", "clue", "background knowledge", "prefix", "suffix", "false friends"]:
                by_unit[4][term] = term
        for unit in range(1, count + 1):
            terms = sorted(by_unit[unit].values(), key=str.casefold)
            if not terms:
                raise ValueError(f"Missing vocabulary for {name} unit {unit}")
            groups.append(dict(book=name, unit=unit, scene=scenes.get(unit, "shared"), words=terms))
    return groups


def export(groups, clients):
    metadata = [dict(id=key, zh=zh, label=en, icon=icon) for key, zh, en, icon, _ in SCENES]

    def save(path, rows):
        lines = ("  " + json.dumps(row, ensure_ascii=False) for row in rows)
        path.write_text("[\n" + ",\n".join(lines) + "\n]\n", encoding="utf-8")

    save(ROOT / "data/vocabulary.json", groups)
    save(ROOT / "internal/grammar/scenes.json", metadata)
    for client in clients:
        save(client / "data/scenes.json", metadata)
    print(f"{len(metadata)} scenes, {len(groups)} units, "
          f"{len({word.casefold() for group in groups for word in group['words']})} distinct entries")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("books", type=Path)
    parser.add_argument("--client", type=Path, action="append", default=[],
                        help="Also sync scene labels to this web or app repository")
    args = parser.parse_args()

    def read(book, start, end):
        matches = list(args.books.glob(f"English Vocabulary in Use {BOOKS[book][1]} Edition*.pdf"))
        if len(matches) != 1:
            raise ValueError(f"Expected one {BOOKS[book][1]} PDF, found {len(matches)}")
        return read_index(matches[0], book, start, end)

    export(classify(read), args.client)
