package grammar

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"unicode"
)

// A custom topic can be written in either UI language. These are lookup
// hints only. The model always gets the learner's own topic unchanged.
var topicHints = map[string]string{
	"home":          "家务 居家 装修 住房 租房 家庭 厨房 卧室 客厅 打扫 公寓 home house chores apartment",
	"relationships": "家人 朋友 亲戚 婚礼 婚姻 感情 同伴 友谊 friend family wedding",
	"school":        "上课 校园 考试 同学 学校 学习 课程 大学 老师 作业 教室 school study class exam university",
	"work":          "职场 办公 公司 会议 面试 同事 工作 项目 客户 商务 business work meeting interview job office deadline project",
	"shopping":      "购物 消费 买 退货 换货 退款 商场 商品 商店 衣服 网购 shopping store refund clothes payment",
	"food":          "餐厅 餐馆 饭店 点餐 菜单 饮品 咖啡 做饭 吃饭 食物 外卖 烹饪 food restaurant coffee café cafe meal cooking",
	"travel":        "旅行 旅游 机票 航班 机场 酒店 入住 住宿 出差 车票 地铁 出行 交通 火车 travel hotel flight airport train bus ticket",
	"leisure":       "游戏 运动 兴趣 休闲 球赛 电影 音乐 健身 篮球 读书 sport game gaming film music leisure",
	"health":        "看病 就医 医疗 健康 医院 医生 药店 身体 生病 hospital clinic doctor health illness",
	"digital":       "上网 电脑 手机 网络 科技 互联网 软件 媒体 社交平台 digital phone computer online software internet",
	"nature":        "天气 气候 环境 自然 环保 动物 森林 海洋 植物 weather nature animals conservation climate environment",
	"society":       "历史 文化 社会 节日 经济 政治 博物馆 传统 society history culture festival politics",
	"conversation":  "交流 道歉 建议 邀请 沟通 感谢 赞美 讨论 看法 意见 conversation apology invitation advice",
}

func customVocabularyScene(topic string) string {
	text := strings.ToLower(topic)
	tokens := " " + strings.Join(strings.FieldsFunc(text, func(r rune) bool { return r < 'a' || r > 'z' }), " ") + " "
	best, score := "shared", 0
	for _, s := range vocabularyScenes {
		matches := 0
		for _, hint := range strings.Fields(topicHints[s.ID]) {
			if hint[0] >= 'a' && hint[0] <= 'z' {
				if strings.Contains(tokens, " "+hint+" ") {
					matches++
				}
			} else if strings.Contains(text, hint) {
				matches++
			}
		}
		// When both the activity and its participants are named, prefer
		// the activity (e.g. "travel with a friend").
		if matches > score || (matches == score && best == "relationships") {
			best, score = s.ID, matches
		}
	}
	return best
}

type vocabularySampler struct {
	catalog vocabularyCatalog
	history *vocabularyIndex
	units   map[string]int
	words   map[string]int
}

func newVocabularySampler(c vocabularyCatalog) *vocabularySampler {
	return &vocabularySampler{catalog: c, units: map[string]int{}, words: map[string]int{}}
}

// Narrow a free-text topic to units containing words the learner mentioned.
// With no scene hint, search the entire volume (including general-language
// units). A literal match ranks ahead of other suggestions from the same unit.
func (s *vocabularySampler) customPool(topic, book string) ([]VocabularyUnit, map[string]bool) {
	id := customVocabularyScene(topic)
	query := lexicalText(topic)
	for zh, word := range map[string]string{
		"酒店": "hotel", "入住": "check in", "机场": "airport", "航班": "flight",
		"火车": "train", "退款": "refund", "菜单": "menu", "餐厅": "restaurant",
		"咖啡": "coffee", "考试": "exam", "作业": "homework", "面试": "interview",
		"电脑": "computer", "医生": "doctor", "婚礼": "wedding", "厨房": "kitchen",
	} {
		if strings.Contains(topic, zh) {
			query += word + " "
		}
	}
	matches := map[string]bool{}
	var best []VocabularyUnit
	high := 0
	for scene, books := range s.catalog {
		if id != "shared" && scene != id {
			continue
		}
		for _, unit := range books[book] {
			score := 0
			for _, word := range unit.Words {
				if len(word) >= 4 && strings.Contains(query, lexicalText(word)) {
					matches[word] = true
					score += len(strings.Fields(word))
				}
			}
			if score > high {
				best = nil
				high = score
			}
			if score > 0 && score == high {
				best = append(best, unit)
			}
		}
	}
	if len(best) > 0 {
		return best, matches
	}
	pool := s.catalog[id][book]
	if id == "shared" {
		// Unknown topics get optional time expressions instead of an
		// unrelated thematic unit. These are never a requirement.
		timeUnit := map[string]int{"elementary": 52, "intermediate": 60, "upper": 53, "advanced": 60}[book]
		for _, u := range pool {
			if u.Unit == timeUnit {
				return []VocabularyUnit{u}, nil
			}
		}
	}
	return pool, nil
}

func (s *vocabularySampler) covered(word string) bool {
	if s.history == nil {
		return false
	}
	term := s.history.words[strings.ToLower(word)]
	return term != nil && term.Questions > 0
}

func (s *vocabularySampler) hasNewWord(unit VocabularyUnit) bool {
	if s.history != nil {
		for _, w := range unit.Words {
			if s.words[strings.ToLower(w)] == 0 && !s.covered(w) {
				return true
			}
		}
	}
	return false
}

func (s *vocabularySampler) pick(scene, level, custom string, count int) (VocabularyUnit, error) {
	book := vocabularyBook(level)
	pool := s.catalog[vocabularySceneID(scene)][book]
	var preferred map[string]bool
	if scene == "custom" {
		pool, preferred = s.customPool(custom, book)
	}
	if len(pool) == 0 {
		return VocabularyUnit{}, generationFailure(503, "Vocabulary is unavailable for this scenario.")
	}
	// Rotate through units before repeating, and use one unit per question
	// so the candidates are related even in a wide topic like travel.
	key := func(u VocabularyUnit) string { return fmt.Sprintf("%s/%d", u.Book, u.Unit) }
	start := rand.IntN(len(pool))
	unit := pool[start]
	fresh := s.hasNewWord(unit)
	for i := 1; i < len(pool); i++ {
		candidate := pool[(start+i)%len(pool)]
		hasNew := s.hasNewWord(candidate)
		if (hasNew && !fresh) || (hasNew == fresh && s.units[key(candidate)] < s.units[key(unit)]) {
			unit, fresh = candidate, hasNew
		}
	}
	s.units[key(unit)]++
	unit.Words = s.sampleWords(slices.Clone(unit.Words), level, preferred, count)
	return unit, nil
}

func (s *vocabularySampler) sampleWords(words []string, level string, preferred map[string]bool, count int) []string {
	rand.Shuffle(len(words), func(i, j int) { words[i], words[j] = words[j], words[i] })
	rank := func(a, b string) int {
		if preferred[a] != preferred[b] {
			if preferred[a] {
				return -1
			}
			return 1
		}
		if n := cmp.Compare(s.words[strings.ToLower(a)], s.words[strings.ToLower(b)]); n != 0 {
			return n
		}
		if aUsed, bUsed := s.covered(a), s.covered(b); aUsed != bUsed {
			if aUsed {
				return 1
			}
			return -1
		}
		return 0
	}
	shorter := func(a, b string) int {
		if n := rank(a, b); n != 0 {
			return n
		}
		return cmp.Compare(len(strings.Fields(a)), len(strings.Fields(b)))
	}
	if level == "A1" {
		slices.SortStableFunc(words, shorter)
	} else if s.history != nil && len(words) > 1 {
		// Let phrases compete for the primary target. Prefer short alternatives
		// of the same priority so a difficult phrase need not force a rewrite.
		first := slices.Index(words, slices.MinFunc(words, rank))
		words[0], words[first] = words[first], words[0]
		slices.SortStableFunc(words[1:], shorter)
	} else {
		slices.SortStableFunc(words, rank)
	}
	words = words[:min(count, len(words))]
	for _, word := range words {
		s.words[strings.ToLower(word)]++
	}
	return slices.Clone(words)
}

// Retry within one unit of the same scene and level. Neither the shared
// catalog nor the original session plan may be shuffled or overwritten.
func (catalog vocabularyCatalog) replacementWords(scene, level string, original []string) []string {
	pool := catalog[vocabularySceneID(scene)][vocabularyBook(level)]
	excluded := make(map[string]bool, len(original))
	for _, word := range original {
		excluded[lexicalText(word)] = true
	}
	var best []string
	for _, i := range rand.Perm(len(pool)) {
		var fresh []string
		for _, word := range pool[i].Words {
			if !excluded[lexicalText(word)] {
				fresh = append(fresh, word)
			}
		}
		if len(fresh) > len(best) {
			best = fresh
		}
		if len(best) >= 3 {
			break
		}
	}
	if len(best) == 0 {
		return nil
	}
	return newVocabularySampler(catalog).sampleWords(best, level, nil, 3)
}

func (g *Generator) prepareVocabulary(input *TrainingInput) error {
	if input.Provider == "bank" || len(input.vocabulary) > 0 || g.Vocabulary == nil {
		return nil
	}
	return g.planVocabulary(input, nil)
}

func (g *Generator) planVocabulary(input *TrainingInput, history *vocabularyIndex) error {
	order, err := planQuestionOrder(*input)
	if err != nil {
		return generationFailure(400, err.Error())
	}
	scenes := selectedScenarios(*input)
	if len(scenes) == 0 {
		return generationFailure(400, "Choose a scenario.")
	}
	levels := map[int]string{}
	for _, r := range g.Content.Rules {
		levels[r.ID] = r.Level
	}
	sampler := newVocabularySampler(g.Vocabulary)
	sampler.history = history
	plan := make([]VocabularyUnit, 0, input.Count)
	for i, ruleID := range order {
		scene := scenes[i%len(scenes)]
		selected, err := sampler.pick(scene, levels[ruleID], input.CustomScene, 3)
		if err != nil {
			return err
		}
		plan = append(plan, selected)
	}
	input.vocabulary = plan
	return nil
}

// Delimit words so "train" cannot match "training". Case, hyphenation,
// apostrophes and surrounding punctuation do not change a lexical match.
func lexicalText(text string) string {
	tokens := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	return " " + strings.Join(tokens, " ") + " "
}

func usesVocabulary(text string, words []string) bool {
	sentence := lexicalText(text)
	for _, word := range words {
		if strings.Contains(sentence, lexicalText(word)) {
			return true
		}
	}
	return false
}
